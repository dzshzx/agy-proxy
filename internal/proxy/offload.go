package proxy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
)

type OffloadResult struct {
	Body         []byte
	Rewritten    bool
	RemovedItems int
	SavedBytes   int64
}

var (
	needleInlinePrefix  = []byte(`"inline`)
	needleInlineCamel   = []byte(`"inlineData"`)
	needleInlineSnake   = []byte(`"inline_data"`)
	needleFuncCallCamel = []byte(`"functionCall"`)
	needleFuncCallSnake = []byte(`"function_call"`)
	roleUserLiteral     = []byte(`"user"`)
	roleModelLiteral    = []byte(`"model"`)

	companionMediaMetadataKeys = []string{
		"videoMetadata", "video_metadata",
		"imageMetadata", "image_metadata",
		"audioMetadata", "audio_metadata",
		"documentMetadata", "document_metadata",
		"spreadsheetMetadata", "spreadsheet_metadata",
		"mediaResolution", "media_resolution",
		"mediaProcessing", "media_processing",
	}
)

func IsInferenceGeneratePath(path string) bool {
	return strings.HasSuffix(path, ":streamGenerateContent") ||
		strings.HasSuffix(path, ":generateContent")
}

type mediaLocation struct {
	contentIdx  int
	partIdx     int
	funcPartIdx int // -1 for direct Part.inlineData, >= 0 for FunctionResponse.parts[k].inlineData
	mimeType    string
	b64Len      int
	turnIdx     int
}

type partCoord struct {
	ci int
	pi int
}

type parsedFuncResp struct {
	key     string
	frMap   map[string]json.RawMessage
	frParts []map[string]json.RawMessage
}

// OffloadHistoricalMedia strips large inlineData blobs from completed prior user turns
// (and, when turnBudget > 0, evicts the oldest inline media exceeding the active turn's
// byte budget while preserving the newest media items). Non-media turns and untouched JSON
// subtrees remain verbatim json.RawMessage slices so rewritten bytes stay deterministic
// across subsequent turns, allowing server-side prefix KV caches to re-stabilize.
func OffloadHistoricalMedia(raw []byte, keepTurns, minBytes, turnBudget int) OffloadResult {
	if !hasMediaNeedle(raw) {
		return OffloadResult{Body: raw}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return OffloadResult{Body: raw}
	}

	// Support both Cloud Code v1internal envelope {"request":{"contents":[...]}}
	// and direct Gemini API {"contents":[...]}.
	var reqMap map[string]json.RawMessage
	wrappedInRequest := false
	if reqRaw, ok := top["request"]; ok && hasMediaNeedle(reqRaw) {
		if err := json.Unmarshal(reqRaw, &reqMap); err == nil && reqMap["contents"] != nil {
			wrappedInRequest = true
		}
	}
	if !wrappedInRequest {
		if top["contents"] == nil || !hasMediaNeedle(top["contents"]) {
			return OffloadResult{Body: raw}
		}
		reqMap = top
	}

	var rawContents []json.RawMessage
	if err := json.Unmarshal(reqMap["contents"], &rawContents); err != nil || len(rawContents) <= 1 {
		return OffloadResult{Body: raw}
	}

	parsedContents := make([]map[string]json.RawMessage, len(rawContents))
	parsedParts := make([][]map[string]json.RawMessage, len(rawContents))
	cachedFRs := map[partCoord][]parsedFuncResp{}
	var locations []mediaLocation

	currentTurn := -1
	prevModelHadFunctionCall := false
	for ci, cRaw := range rawContents {
		var cMap map[string]json.RawMessage
		if err := json.Unmarshal(cRaw, &cMap); err != nil {
			return OffloadResult{Body: raw}
		}
		role := unquoteRoleOrText(cMap["role"])

		isUserRole := role == "user" || (ci == 0 && role == "")
		isModelRole := role == "model"
		hasMedia := hasMediaNeedle(cRaw)
		hasFuncCall := isModelRole && hasFunctionCallNeedle(cRaw)
		needPromptCheck := isUserRole && currentTurn >= 0 && !prevModelHadFunctionCall

		var parts []map[string]json.RawMessage
		if hasMedia || hasFuncCall || needPromptCheck {
			if err := json.Unmarshal(cMap["parts"], &parts); err != nil && hasMedia {
				return OffloadResult{Body: raw}
			}
		}

		if isModelRole {
			prevModelHadFunctionCall = hasFunctionCallPart(parts)
		} else if isUserRole {
			if currentTurn < 0 || (!prevModelHadFunctionCall && hasRealUserPromptPart(parts)) {
				currentTurn++
			}
			prevModelHadFunctionCall = false
		} else if currentTurn < 0 {
			currentTurn = 0
		}

		if !hasMedia || len(parts) == 0 {
			continue
		}

		parsedContents[ci] = cMap
		parsedParts[ci] = parts

		for pi, pm := range parts {
			if mime, b64Len, ok := inspectInlineBlob(pm); ok && b64Len >= minBytes {
				locations = append(locations, mediaLocation{
					contentIdx:  ci,
					partIdx:     pi,
					funcPartIdx: -1,
					mimeType:    mime,
					b64Len:      b64Len,
					turnIdx:     currentTurn,
				})
			}
			if frs := parseMediaFunctionResponses(pm); len(frs) > 0 {
				coord := partCoord{ci: ci, pi: pi}
				cachedFRs[coord] = frs
				for _, fr := range frs {
					for fpi, fpm := range fr.frParts {
						if mime, b64Len, ok := inspectInlineBlob(fpm); ok && b64Len >= minBytes {
							locations = append(locations, mediaLocation{
								contentIdx:  ci,
								partIdx:     pi,
								funcPartIdx: fpi,
								mimeType:    mime,
								b64Len:      b64Len,
								turnIdx:     currentTurn,
							})
						}
					}
				}
			}
		}
	}

	if len(locations) == 0 {
		return OffloadResult{Body: raw}
	}

	totalTurns := currentTurn + 1
	activeStartTurn := max(totalTurns-keepTurns, 0)
	lastContentIdx := len(rawContents) - 1

	frEvictSet := map[partCoord]map[int]mediaLocation{}
	directEvict := map[partCoord]mediaLocation{}
	dirtyContents := map[int]bool{}
	removedCount := 0
	activeRetainedBytes := 0
	keptAtLeastOneInLastContent := false

	recordEviction := func(loc mediaLocation) {
		removedCount++
		dirtyContents[loc.contentIdx] = true
		coord := partCoord{ci: loc.contentIdx, pi: loc.partIdx}
		if loc.funcPartIdx < 0 {
			directEvict[coord] = loc
			return
		}
		if frEvictSet[coord] == nil {
			frEvictSet[coord] = map[int]mediaLocation{}
		}
		frEvictSet[coord][loc.funcPartIdx] = loc
	}

	for idx := len(locations) - 1; idx >= 0; idx-- {
		loc := locations[idx]
		if loc.contentIdx == lastContentIdx && !keptAtLeastOneInLastContent {
			keptAtLeastOneInLastContent = true
			activeRetainedBytes += loc.b64Len
			continue
		}
		if loc.turnIdx < activeStartTurn {
			recordEviction(loc)
			continue
		}
		if turnBudget > 0 && activeRetainedBytes > 0 && activeRetainedBytes+loc.b64Len > turnBudget {
			recordEviction(loc)
			continue
		}
		activeRetainedBytes += loc.b64Len
	}

	if removedCount == 0 {
		return OffloadResult{Body: raw}
	}

	// Build a composite tree containing verbatim json.RawMessage leaves for untouched subtrees
	// and Go maps/slices along dirty paths so the final serialization performs one single pass.
	outContents := make([]any, len(rawContents))
	for ci, cRaw := range rawContents {
		if !dirtyContents[ci] {
			outContents[ci] = cRaw
			continue
		}
		outContents[ci] = rewriteDirtyContent(ci, parsedContents[ci], parsedParts[ci], directEvict, frEvictSet, cachedFRs)
	}

	outReq := make(map[string]any, len(reqMap))
	for k, v := range reqMap {
		outReq[k] = v
	}
	outReq["contents"] = outContents

	var outTop any = outReq
	if wrappedInRequest {
		topMap := make(map[string]any, len(top))
		for k, v := range top {
			topMap[k] = v
		}
		topMap["request"] = outReq
		outTop = topMap
	}

	out, err := marshalCompactNoEscapeWithCap(outTop, min(len(raw), 4<<20))
	if err != nil {
		return OffloadResult{Body: raw}
	}

	var saved int64
	if len(raw) > len(out) {
		saved = int64(len(raw) - len(out))
	}
	return OffloadResult{
		Body:         out,
		Rewritten:    true,
		RemovedItems: removedCount,
		SavedBytes:   saved,
	}
}

func rewriteDirtyContent(
	ci int,
	cMap map[string]json.RawMessage,
	parts []map[string]json.RawMessage,
	directEvict map[partCoord]mediaLocation,
	frEvictSet map[partCoord]map[int]mediaLocation,
	cachedFRs map[partCoord][]parsedFuncResp,
) map[string]any {
	outParts := make([]any, len(parts))
	for pi, pm := range parts {
		coord := partCoord{ci: ci, pi: pi}
		loc, hasDirect := directEvict[coord]
		fpiMap, hasFR := frEvictSet[coord]
		if !hasDirect && !hasFR {
			outParts[pi] = pm
			continue
		}

		partOut := make(map[string]any, len(pm)+1)
		for k, v := range pm {
			partOut[k] = v
		}
		if hasDirect {
			applyDirectPartEviction(partOut, pm["text"], loc)
		}
		if hasFR {
			applyFuncRespEviction(partOut, cachedFRs[coord], fpiMap)
		}
		outParts[pi] = partOut
	}

	outContent := make(map[string]any, len(cMap))
	for k, v := range cMap {
		outContent[k] = v
	}
	outContent["parts"] = outParts
	return outContent
}

func applyDirectPartEviction(partOut map[string]any, origTextRaw json.RawMessage, loc mediaLocation) {
	delete(partOut, "inlineData")
	delete(partOut, "inline_data")
	for _, metaKey := range companionMediaMetadataKeys {
		delete(partOut, metaKey)
	}
	approxRawKiB := max((loc.b64Len*3/4)/1024, 1)
	note := fmt.Sprintf("[Historical media (%s, ~%d KiB) offloaded by agy-proxy after prior turn; re-read original file if raw inspection is needed.]", loc.mimeType, approxRawKiB)
	if existingText := unquoteRoleOrText(origTextRaw); existingText != "" {
		note = existingText + "\n" + note
	}
	partOut["text"] = note
}

func applyFuncRespEviction(partOut map[string]any, frs []parsedFuncResp, fpiMap map[int]mediaLocation) {
	for _, fr := range frs {
		kept := make([]map[string]json.RawMessage, 0, len(fr.frParts))
		evictedItems := 0
		evictedB64 := 0
		for fpi, fpm := range fr.frParts {
			if loc, drop := fpiMap[fpi]; drop {
				evictedItems++
				evictedB64 += loc.b64Len
			} else {
				kept = append(kept, fpm)
			}
		}
		if evictedItems == 0 {
			continue
		}

		frOut := make(map[string]any, len(fr.frMap)+1)
		for k, v := range fr.frMap {
			frOut[k] = v
		}
		if len(kept) == 0 {
			delete(frOut, "parts")
		} else {
			frOut["parts"] = kept
		}

		var respMap map[string]json.RawMessage
		if respRaw, hasResp := fr.frMap["response"]; hasResp {
			_ = json.Unmarshal(respRaw, &respMap)
		}
		respOut := make(map[string]any, len(respMap)+1)
		for k, v := range respMap {
			respOut[k] = v
		}
		approxKiB := max((evictedB64*3/4)/1024, 1)
		respOut["_media_offloaded"] = fmt.Sprintf(
			"Historical inline media (%d item(s), ~%d KiB) offloaded by agy-proxy after prior turn; call read_file again if visual/audio re-inspection is needed.",
			evictedItems, approxKiB,
		)
		frOut["response"] = respOut
		partOut[fr.key] = frOut
	}
}

func lookupEitherKey(m map[string]json.RawMessage, camel, snake string) (string, json.RawMessage, bool) {
	if v, ok := m[camel]; ok {
		return camel, v, true
	}
	if v, ok := m[snake]; ok {
		return snake, v, true
	}
	return "", nil, false
}

func parseMediaFunctionResponses(pm map[string]json.RawMessage) []parsedFuncResp {
	var out []parsedFuncResp
	for _, frKey := range []string{"functionResponse", "function_response"} {
		frRaw, ok := pm[frKey]
		if !ok || !hasMediaNeedle(frRaw) {
			continue
		}
		var frMap map[string]json.RawMessage
		if err := json.Unmarshal(frRaw, &frMap); err != nil {
			continue
		}
		var frParts []map[string]json.RawMessage
		if err := json.Unmarshal(frMap["parts"], &frParts); err != nil {
			continue
		}
		out = append(out, parsedFuncResp{key: frKey, frMap: frMap, frParts: frParts})
	}
	return out
}

func hasMediaNeedle(b []byte) bool {
	idx := bytes.Index(b, needleInlinePrefix)
	if idx < 0 {
		return false
	}
	tail := b[idx:]
	return bytes.Contains(tail, needleInlineCamel) || bytes.Contains(tail, needleInlineSnake)
}

func hasFunctionCallNeedle(b []byte) bool {
	return bytes.Contains(b, needleFuncCallCamel) || bytes.Contains(b, needleFuncCallSnake)
}

func hasFunctionCallPart(parts []map[string]json.RawMessage) bool {
	for _, p := range parts {
		if _, _, ok := lookupEitherKey(p, "functionCall", "function_call"); ok {
			return true
		}
	}
	return false
}

func hasRealUserPromptPart(parts []map[string]json.RawMessage) bool {
	for _, p := range parts {
		if _, _, isFR := lookupEitherKey(p, "functionResponse", "function_response"); !isFR {
			return true
		}
	}
	return false
}

// jsonStringLen measures the decoded byte length of a JSON string without allocating
// a multi-megabyte heap string on clean base64 payloads.
type jsonStringLen int

func (l *jsonStringLen) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		*l = 0
		return nil
	}
	if len(b) >= 2 && b[0] == '"' && b[len(b)-1] == '"' && bytes.IndexByte(b[1:len(b)-1], '\\') < 0 {
		*l = jsonStringLen(len(b) - 2)
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	*l = jsonStringLen(len(s))
	return nil
}

func inspectInlineBlob(partMap map[string]json.RawMessage) (mimeType string, b64Len int, ok bool) {
	_, blobRaw, exists := lookupEitherKey(partMap, "inlineData", "inline_data")
	if !exists {
		return "", 0, false
	}
	var blob struct {
		MimeType  string        `json:"mimeType"`
		MimeSnake string        `json:"mime_type"`
		Data      jsonStringLen `json:"data"`
	}
	if err := json.Unmarshal(blobRaw, &blob); err != nil || blob.Data <= 0 {
		return "", 0, false
	}
	return cmp.Or(blob.MimeType, blob.MimeSnake, "application/octet-stream"), int(blob.Data), true
}

func unquoteRoleOrText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if bytes.Equal(raw, roleUserLiteral) {
		return "user"
	}
	if bytes.Equal(raw, roleModelLiteral) {
		return "model"
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func marshalCompactNoEscapeWithCap(v any, capHint int) ([]byte, error) {
	var buf bytes.Buffer
	if capHint > 0 {
		buf.Grow(capHint)
	}
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
