package proxy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type OffloadResult struct {
	Body         []byte
	Rewritten    bool
	RemovedItems int
	DedupItems   int
	SavedBytes   int64
}

type MediaProcessOptions struct {
	OffloadMedia      bool
	OffloadKeepTurns  int
	OffloadMinBytes   int
	OffloadTurnBudget int
	TrimVideo         bool
	VideoTrimMinBytes int
}

type MediaProcessResult struct {
	Body           []byte
	Rewritten      bool
	OffloadedItems int
	DedupItems     int
	SavedOffload   int64
	TrimmedItems   int
	TrimCacheHits  int
	SavedTrim      int64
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
	origB64Len  int
	turnIdx     int
	partMap     map[string]json.RawMessage
	dataRaw     json.RawMessage
	dedupReason bool
}

type trimmedPartSpec struct {
	trimmedB64   string
	metaKey      string
	metaMap      map[string]json.RawMessage
	stripOffsets bool
	savedB64     int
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

// OffloadHistoricalMedia strips large inlineData blobs from completed prior user turns,
// deduplicates identical active-turn inline media, and (when turnBudget > 0) evicts the
// oldest inline media exceeding the active turn's byte budget while preserving the newest
// media items. Non-media turns and untouched JSON subtrees remain verbatim json.RawMessage
// slices so rewritten bytes stay deterministic across subsequent turns.
func OffloadHistoricalMedia(raw []byte, keepTurns, minBytes, turnBudget int) OffloadResult {
	res := ProcessMediaPayload(context.Background(), raw, MediaProcessOptions{
		OffloadMedia:      true,
		OffloadKeepTurns:  keepTurns,
		OffloadMinBytes:   minBytes,
		OffloadTurnBudget: turnBudget,
	}, nil)
	return OffloadResult{
		Body:         res.Body,
		Rewritten:    res.Rewritten,
		RemovedItems: res.OffloadedItems,
		DedupItems:   res.DedupItems,
		SavedBytes:   res.SavedOffload,
	}
}

// ProcessMediaPayload performs single-pass media governance on :generateContent and
// :streamGenerateContent payloads:
//  1. Evict completed prior-turn inlineData (when OffloadMedia is enabled) before any transcoding.
//  2. Trim/resample surviving active-turn video/* blobs using ffmpeg (when TrimVideo is enabled),
//     updating effective sizes before budget enforcement.
//  3. Deduplicate exact duplicate active-turn inlineData and enforce OffloadTurnBudget using
//     post-trim sizes (when OffloadMedia is enabled).
func ProcessMediaPayload(ctx context.Context, raw []byte, opts MediaProcessOptions, trimmer *VideoTrimmer) MediaProcessResult {
	if (!opts.OffloadMedia && !opts.TrimVideo) || !hasMediaNeedle(raw) {
		return MediaProcessResult{Body: raw}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return MediaProcessResult{Body: raw}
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
			return MediaProcessResult{Body: raw}
		}
		reqMap = top
	}

	var rawContents []json.RawMessage
	if err := json.Unmarshal(reqMap["contents"], &rawContents); err != nil || len(rawContents) == 0 {
		return MediaProcessResult{Body: raw}
	}
	if !opts.TrimVideo && len(rawContents) <= 1 {
		return MediaProcessResult{Body: raw}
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
			return MediaProcessResult{Body: raw}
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
				return MediaProcessResult{Body: raw}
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
			if mime, b64Len, dataRaw, ok := inspectInlineBlob(pm); ok {
				locations = append(locations, mediaLocation{
					contentIdx:  ci,
					partIdx:     pi,
					funcPartIdx: -1,
					mimeType:    mime,
					b64Len:      b64Len,
					origB64Len:  b64Len,
					turnIdx:     currentTurn,
					partMap:     pm,
					dataRaw:     dataRaw,
				})
			}
			if frs := parseMediaFunctionResponses(pm); len(frs) > 0 {
				coord := partCoord{ci: ci, pi: pi}
				cachedFRs[coord] = frs
				for _, fr := range frs {
					for fpi, fpm := range fr.frParts {
						if mime, b64Len, dataRaw, ok := inspectInlineBlob(fpm); ok {
							locations = append(locations, mediaLocation{
								contentIdx:  ci,
								partIdx:     pi,
								funcPartIdx: fpi,
								mimeType:    mime,
								b64Len:      b64Len,
								origB64Len:  b64Len,
								turnIdx:     currentTurn,
								partMap:     fpm,
								dataRaw:     dataRaw,
							})
						}
					}
				}
			}
		}
	}

	if len(locations) == 0 {
		return MediaProcessResult{Body: raw}
	}

	totalTurns := currentTurn + 1
	activeStartTurn := max(totalTurns-opts.OffloadKeepTurns, 0)
	lastContentIdx := len(rawContents) - 1

	frEvictSet := map[partCoord]map[int]mediaLocation{}
	directEvict := map[partCoord]mediaLocation{}
	frTrimSet := map[partCoord]map[int]trimmedPartSpec{}
	directTrim := map[partCoord]trimmedPartSpec{}
	dirtyContents := map[int]bool{}

	evictedIdx := make([]bool, len(locations))
	removedCount := 0
	dedupCount := 0
	trimmedCount := 0
	trimCacheHits := 0
	var savedOffloadApprox int64
	var savedTrimApprox int64

	recordEviction := func(idx int, dedup bool) {
		if evictedIdx[idx] {
			return
		}
		evictedIdx[idx] = true
		loc := locations[idx]
		loc.dedupReason = dedup
		removedCount++
		if dedup {
			dedupCount++
		}
		savedOffloadApprox += int64(loc.origB64Len)
		dirtyContents[loc.contentIdx] = true
		coord := partCoord{ci: loc.contentIdx, pi: loc.partIdx}
		if loc.funcPartIdx < 0 {
			directEvict[coord] = loc
			delete(directTrim, coord)
			return
		}
		if frEvictSet[coord] == nil {
			frEvictSet[coord] = map[int]mediaLocation{}
		}
		frEvictSet[coord][loc.funcPartIdx] = loc
		if tm := frTrimSet[coord]; tm != nil {
			delete(tm, loc.funcPartIdx)
		}
	}

	// Phase 1: Evict completed prior-turn media first so we never waste ffmpeg CPU on dead turns.
	keptNewestInLast := false
	if opts.OffloadMedia {
		for idx := len(locations) - 1; idx >= 0; idx-- {
			loc := locations[idx]
			if loc.origB64Len < opts.OffloadMinBytes {
				continue
			}
			if loc.contentIdx == lastContentIdx && !keptNewestInLast {
				keptNewestInLast = true
				continue
			}
			if loc.turnIdx < activeStartTurn {
				recordEviction(idx, false)
			}
		}
	}

	// Phase 2: Trim/resample surviving video/* media items with videoMetadata.
	if opts.TrimVideo && trimmer != nil {
		minTrimB64 := (opts.VideoTrimMinBytes * 4) / 3
		for idx := range locations {
			if evictedIdx[idx] {
				continue
			}
			loc := &locations[idx]
			if !isVideoMIME(loc.mimeType) || loc.b64Len < minTrimB64 {
				continue
			}
			metaKey, metaMap, spec, hasMeta := ParseVideoMetadata(loc.partMap)
			if !hasMeta || !spec.Eligible() {
				continue
			}
			origB64, ok := decodeJSONStringFast(loc.dataRaw)
			if !ok || len(origB64) < minTrimB64 {
				continue
			}
			trimmedB64, cacheHit, trimmed := trimmer.TrimBase64(ctx, origB64, spec)
			if cacheHit {
				trimCacheHits++
			}
			if !trimmed {
				continue
			}
			saved := len(origB64) - len(trimmedB64)
			tspec := trimmedPartSpec{
				trimmedB64:   trimmedB64,
				metaKey:      metaKey,
				metaMap:      metaMap,
				stripOffsets: spec.HasStart || spec.HasEnd,
				savedB64:     saved,
			}
			loc.b64Len = len(trimmedB64)
			loc.mimeType = "video/mp4"
			dirtyContents[loc.contentIdx] = true
			coord := partCoord{ci: loc.contentIdx, pi: loc.partIdx}
			if loc.funcPartIdx < 0 {
				directTrim[coord] = tspec
			} else {
				if frTrimSet[coord] == nil {
					frTrimSet[coord] = map[int]trimmedPartSpec{}
				}
				frTrimSet[coord][loc.funcPartIdx] = tspec
			}
		}
	}

	// Phase 3: Deduplicate exact active-turn duplicates & enforce OffloadTurnBudget using post-trim sizes.
	if opts.OffloadMedia {
		activeRetainedBytes := 0
		keptAtLeastOneInLastContent := false
		seenActiveKeys := map[[32]byte]struct{}{}

		for idx := len(locations) - 1; idx >= 0; idx-- {
			if evictedIdx[idx] {
				continue
			}
			loc := locations[idx]
			if loc.origB64Len < opts.OffloadMinBytes {
				continue
			}

			var trimmedData string
			coord := partCoord{ci: loc.contentIdx, pi: loc.partIdx}
			if loc.funcPartIdx < 0 {
				if ts, ok := directTrim[coord]; ok {
					trimmedData = ts.trimmedB64
				}
			} else if tm := frTrimSet[coord]; tm != nil {
				if ts, ok := tm[loc.funcPartIdx]; ok {
					trimmedData = ts.trimmedB64
				}
			}
			dkey := computeMediaDedupKey(loc.mimeType, loc.dataRaw, trimmedData, loc.partMap)

			if loc.contentIdx == lastContentIdx && !keptAtLeastOneInLastContent {
				keptAtLeastOneInLastContent = true
				activeRetainedBytes += loc.b64Len
				seenActiveKeys[dkey] = struct{}{}
				continue
			}

			if _, dup := seenActiveKeys[dkey]; dup {
				recordEviction(idx, true)
				continue
			}

			if opts.OffloadTurnBudget > 0 && activeRetainedBytes > 0 && activeRetainedBytes+loc.b64Len > opts.OffloadTurnBudget {
				recordEviction(idx, false)
				continue
			}

			activeRetainedBytes += loc.b64Len
			seenActiveKeys[dkey] = struct{}{}
		}
	}

	// Count surviving trims accurately (exclude any trimmed item later evicted in Phase 3).
	for _, ts := range directTrim {
		trimmedCount++
		savedTrimApprox += int64(ts.savedB64)
	}
	for _, tm := range frTrimSet {
		for _, ts := range tm {
			trimmedCount++
			savedTrimApprox += int64(ts.savedB64)
		}
	}

	if removedCount == 0 && trimmedCount == 0 {
		return MediaProcessResult{
			Body:          raw,
			TrimCacheHits: trimCacheHits,
		}
	}

	// Build a composite tree containing verbatim json.RawMessage leaves for untouched subtrees
	// and Go maps/slices along dirty paths so the final serialization performs one single pass.
	outContents := make([]any, len(rawContents))
	for ci, cRaw := range rawContents {
		if !dirtyContents[ci] {
			outContents[ci] = cRaw
			continue
		}
		outContents[ci] = rewriteDirtyContent(ci, parsedContents[ci], parsedParts[ci], directEvict, directTrim, frEvictSet, frTrimSet, cachedFRs)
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
		return MediaProcessResult{Body: raw}
	}

	var totalSaved int64
	if len(raw) > len(out) {
		totalSaved = int64(len(raw) - len(out))
	}
	var savedOffload, savedTrim int64
	switch {
	case savedOffloadApprox > 0 && savedTrimApprox == 0:
		savedOffload = totalSaved
	case savedTrimApprox > 0 && savedOffloadApprox == 0:
		savedTrim = totalSaved
	case savedOffloadApprox+savedTrimApprox > 0:
		savedTrim = min(savedTrimApprox, totalSaved)
		savedOffload = totalSaved - savedTrim
	}

	return MediaProcessResult{
		Body:           out,
		Rewritten:      true,
		OffloadedItems: removedCount,
		DedupItems:     dedupCount,
		SavedOffload:   savedOffload,
		TrimmedItems:   trimmedCount,
		TrimCacheHits:  trimCacheHits,
		SavedTrim:      savedTrim,
	}
}

func isVideoMIME(mime string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mime)), "video/")
}

func decodeJSONStringFast(raw json.RawMessage) (string, bool) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && bytes.IndexByte(raw[1:len(raw)-1], '\\') < 0 {
		return string(raw[1 : len(raw)-1]), true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func computeMediaDedupKey(mimeType string, dataRaw json.RawMessage, trimmedB64 string, partMap map[string]json.RawMessage) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(mimeType))))
	_, _ = h.Write([]byte{0})
	if trimmedB64 != "" {
		_, _ = h.Write([]byte(trimmedB64))
	} else {
		_, _ = h.Write(dataRaw)
	}
	_, _ = h.Write([]byte{0})
	// Include companion metadata keys in deterministic sorted order so two calls with
	// different videoMetadata windows (e.g. when ffmpeg is unavailable) are never falsely merged.
	var presentKeys []string
	for _, mk := range companionMediaMetadataKeys {
		if _, ok := partMap[mk]; ok {
			presentKeys = append(presentKeys, mk)
		}
	}
	slices.Sort(presentKeys)
	for _, mk := range presentKeys {
		_, _ = h.Write([]byte(mk))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write(partMap[mk])
		_, _ = h.Write([]byte{0})
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func rewriteDirtyContent(
	ci int,
	cMap map[string]json.RawMessage,
	parts []map[string]json.RawMessage,
	directEvict map[partCoord]mediaLocation,
	directTrim map[partCoord]trimmedPartSpec,
	frEvictSet map[partCoord]map[int]mediaLocation,
	frTrimSet map[partCoord]map[int]trimmedPartSpec,
	cachedFRs map[partCoord][]parsedFuncResp,
) map[string]any {
	outParts := make([]any, len(parts))
	for pi, pm := range parts {
		coord := partCoord{ci: ci, pi: pi}
		loc, hasDirectEvict := directEvict[coord]
		tSpec, hasDirectTrim := directTrim[coord]
		fpiEvictMap, hasFREvict := frEvictSet[coord]
		fpiTrimMap, hasFRTrim := frTrimSet[coord]
		if !hasDirectEvict && !hasDirectTrim && !hasFREvict && !hasFRTrim {
			outParts[pi] = pm
			continue
		}

		var partOut map[string]any
		if !hasDirectEvict && hasDirectTrim {
			partOut = rewriteTrimmedVideoPart(pm, tSpec.trimmedB64, tSpec.metaKey, tSpec.metaMap, tSpec.stripOffsets)
		} else {
			partOut = make(map[string]any, len(pm)+1)
			for k, v := range pm {
				partOut[k] = v
			}
			if hasDirectEvict {
				applyDirectPartEviction(partOut, pm["text"], loc)
			}
		}
		if hasFREvict || hasFRTrim {
			applyFuncRespRewrite(partOut, cachedFRs[coord], fpiEvictMap, fpiTrimMap)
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
	approxRawKiB := max((loc.origB64Len*3/4)/1024, 1)
	var note string
	if loc.dedupReason {
		note = fmt.Sprintf("[Duplicate inline media (%s, ~%d KiB) deduplicated by agy-proxy; an identical copy is retained later in this request.]", loc.mimeType, approxRawKiB)
	} else {
		note = fmt.Sprintf("[Historical media (%s, ~%d KiB) offloaded by agy-proxy after prior turn; re-read original file if raw inspection is needed.]", loc.mimeType, approxRawKiB)
	}
	if existingText := unquoteRoleOrText(origTextRaw); existingText != "" {
		note = existingText + "\n" + note
	}
	partOut["text"] = note
}

func applyFuncRespRewrite(
	partOut map[string]any,
	frs []parsedFuncResp,
	fpiEvictMap map[int]mediaLocation,
	fpiTrimMap map[int]trimmedPartSpec,
) {
	for _, fr := range frs {
		kept := make([]any, 0, len(fr.frParts))
		evictedItems := 0
		dedupItems := 0
		evictedB64 := 0
		trimmedHere := 0
		for fpi, fpm := range fr.frParts {
			if loc, drop := fpiEvictMap[fpi]; drop {
				evictedItems++
				if loc.dedupReason {
					dedupItems++
				}
				evictedB64 += loc.origB64Len
				continue
			}
			if ts, trim := fpiTrimMap[fpi]; trim {
				trimmedHere++
				kept = append(kept, rewriteTrimmedVideoPart(fpm, ts.trimmedB64, ts.metaKey, ts.metaMap, ts.stripOffsets))
				continue
			}
			kept = append(kept, fpm)
		}
		if evictedItems == 0 && trimmedHere == 0 {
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

		if evictedItems > 0 {
			var respMap map[string]json.RawMessage
			if respRaw, hasResp := fr.frMap["response"]; hasResp {
				_ = json.Unmarshal(respRaw, &respMap)
			}
			respOut := make(map[string]any, len(respMap)+1)
			for k, v := range respMap {
				respOut[k] = v
			}
			approxKiB := max((evictedB64*3/4)/1024, 1)
			if dedupItems == evictedItems {
				respOut["_media_offloaded"] = fmt.Sprintf(
					"Duplicate inline media (%d item(s), ~%d KiB) deduplicated by agy-proxy; an identical copy is retained later in this request.",
					evictedItems, approxKiB,
				)
			} else {
				respOut["_media_offloaded"] = fmt.Sprintf(
					"Historical inline media (%d item(s), ~%d KiB) offloaded by agy-proxy after prior turn; call read_file again if visual/audio re-inspection is needed.",
					evictedItems, approxKiB,
				)
			}
			frOut["response"] = respOut
		}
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

func inspectInlineBlob(partMap map[string]json.RawMessage) (mimeType string, b64Len int, dataRaw json.RawMessage, ok bool) {
	_, blobRaw, exists := lookupEitherKey(partMap, "inlineData", "inline_data")
	if !exists {
		return "", 0, nil, false
	}
	var blob struct {
		MimeType  string          `json:"mimeType"`
		MimeSnake string          `json:"mime_type"`
		Data      json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(blobRaw, &blob); err != nil || len(blob.Data) == 0 {
		return "", 0, nil, false
	}
	var strLen jsonStringLen
	if err := strLen.UnmarshalJSON(blob.Data); err != nil || strLen <= 0 {
		return "", 0, nil, false
	}
	return cmp.Or(blob.MimeType, blob.MimeSnake, "application/octet-stream"), int(strLen), blob.Data, true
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
