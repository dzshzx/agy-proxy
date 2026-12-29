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
	needleFuncRespCamel = []byte(`"functionResponse"`)
	needleFuncRespSnake = []byte(`"function_response"`)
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
	contentIdx    int
	partIdx       int
	funcPartIdx   int // -1 for direct Part.inlineData, >= 0 for FunctionResponse.parts[k].inlineData
	mimeType      string
	b64Len        int
	origB64Len    int
	turnIdx       int
	partMap       map[string]json.RawMessage
	dataRaw       json.RawMessage
	dataUnescaped bool
	evicted       bool
	dedupReason   bool
	trim          *trimmedPartSpec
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
//  2. Trim/resample surviving video/* blobs using ffmpeg (when TrimVideo is enabled),
//     updating effective sizes before budget enforcement (active turns only when OffloadMedia
//     evicted prior turns in Phase 1, or all matching video/* blobs when TrimVideo runs alone).
//  3. Deduplicate exact duplicate active-turn inlineData and enforce OffloadTurnBudget using
//     post-trim sizes (when OffloadMedia is enabled).
func ProcessMediaPayload(ctx context.Context, raw []byte, opts MediaProcessOptions, trimmer *VideoTrimmer) MediaProcessResult {
	if (!opts.OffloadMedia && !opts.TrimVideo) || !hasMediaNeedle(raw) {
		return MediaProcessResult{Body: raw}
	}

	top, reqMap, rawContents, wrappedInRequest, ok := unwrapRequestEnvelope(raw, hasMediaNeedle)
	if !ok {
		return MediaProcessResult{Body: raw}
	}

	parsedContents := make([]map[string]json.RawMessage, len(rawContents))
	parsedParts := make([][]map[string]json.RawMessage, len(rawContents))
	cachedFRs := map[partCoord][]parsedFuncResp{}
	var locations []mediaLocation

	turns := newTurnTracker()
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
		hasFuncResp := isModelRole && hasFunctionResponseNeedle(cRaw)
		needPromptCheck := turns.needUserPromptCheck(isUserRole)

		var parts []map[string]json.RawMessage
		if hasMedia || hasFuncCall || hasFuncResp || needPromptCheck {
			if err := json.Unmarshal(cMap["parts"], &parts); err != nil && hasMedia {
				return MediaProcessResult{Body: raw}
			}
		}

		turns.advance(isUserRole, isModelRole, hasFuncCall, hasFuncResp, parts)

		if !hasMedia || len(parts) == 0 {
			continue
		}

		parsedContents[ci] = cMap
		parsedParts[ci] = parts

		for pi, pm := range parts {
			if mime, b64Len, dataRaw, unescaped, ok := inspectInlineBlob(pm); ok {
				locations = append(locations, mediaLocation{
					contentIdx:    ci,
					partIdx:       pi,
					funcPartIdx:   -1,
					mimeType:      mime,
					b64Len:        b64Len,
					origB64Len:    b64Len,
					turnIdx:       turns.currentTurn,
					partMap:       pm,
					dataRaw:       dataRaw,
					dataUnescaped: unescaped,
				})
			}
			if frs := parseMediaFunctionResponses(pm); len(frs) > 0 {
				coord := partCoord{ci: ci, pi: pi}
				cachedFRs[coord] = frs
				for _, fr := range frs {
					for fpi, fpm := range fr.frParts {
						if mime, b64Len, dataRaw, unescaped, ok := inspectInlineBlob(fpm); ok {
							locations = append(locations, mediaLocation{
								contentIdx:    ci,
								partIdx:       pi,
								funcPartIdx:   fpi,
								mimeType:      mime,
								b64Len:        b64Len,
								origB64Len:    b64Len,
								turnIdx:       turns.currentTurn,
								partMap:       fpm,
								dataRaw:       dataRaw,
								dataUnescaped: unescaped,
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

	totalTurns := turns.totalTurns()
	activeStartTurn := max(totalTurns-opts.OffloadKeepTurns, 0)
	lastContentIdx := len(rawContents) - 1

	removedCount := 0
	dedupCount := 0
	trimmedCount := 0
	trimCacheHits := 0
	var savedOffloadApprox int64
	var savedTrimApprox int64

	recordEviction := func(idx int, dedup bool) {
		loc := &locations[idx]
		if loc.evicted {
			return
		}
		if loc.trim != nil {
			trimmedCount--
			savedTrimApprox -= int64(loc.trim.savedB64)
			loc.trim = nil
		}
		loc.evicted = true
		loc.dedupReason = dedup
		removedCount++
		if dedup {
			dedupCount++
		}
		savedOffloadApprox += int64(loc.origB64Len)
	}

	// Phase 1: Evict completed prior-turn media first so we never waste ffmpeg CPU on dead turns.
	keptNewestInLast := false
	if opts.OffloadMedia {
		for idx := len(locations) - 1; idx >= 0; idx-- {
			loc := &locations[idx]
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
	if opts.TrimVideo && trimmer.available() {
		minTrimB64 := (opts.VideoTrimMinBytes * 4) / 3
		for idx := range locations {
			loc := &locations[idx]
			if loc.evicted || !isVideoMIME(loc.mimeType) || loc.b64Len < minTrimB64 {
				continue
			}
			metaKey, metaMap, spec, hasMeta := ParseVideoMetadata(loc.partMap)
			if !hasMeta || !spec.Eligible() {
				continue
			}
			origB64, ok := decodeJSONBytesFast(loc.dataRaw, loc.dataUnescaped)
			if !ok {
				continue
			}
			trimmedB64, cacheHit, trimmed := trimmer.trimBase64Bytes(ctx, origB64, spec)
			if cacheHit {
				trimCacheHits++
			}
			if !trimmed {
				continue
			}
			saved := len(origB64) - len(trimmedB64)
			loc.trim = &trimmedPartSpec{
				trimmedB64:   trimmedB64,
				metaKey:      metaKey,
				metaMap:      metaMap,
				stripOffsets: spec.HasStart || spec.HasEnd,
				savedB64:     saved,
			}
			loc.b64Len = len(trimmedB64)
			loc.mimeType = "video/mp4"
			trimmedCount++
			savedTrimApprox += int64(saved)
		}
	}

	// Phase 3: Deduplicate exact active-turn duplicates & enforce OffloadTurnBudget using post-trim sizes.
	if opts.OffloadMedia {
		type dedupBucketKey struct {
			mime   string
			b64Len int
		}
		bucketCounts := make(map[dedupBucketKey]int)
		for idx := range locations {
			loc := &locations[idx]
			if loc.evicted || loc.origB64Len < opts.OffloadMinBytes {
				continue
			}
			bucketCounts[dedupBucketKey{
				mime:   strings.ToLower(strings.TrimSpace(loc.mimeType)),
				b64Len: loc.b64Len,
			}]++
		}

		activeRetainedBytes := 0
		keptAtLeastOneInLastContent := false
		var seenActiveKeys map[[32]byte]struct{}

		for idx := len(locations) - 1; idx >= 0; idx-- {
			loc := &locations[idx]
			if loc.evicted || loc.origB64Len < opts.OffloadMinBytes {
				continue
			}

			bkey := dedupBucketKey{
				mime:   strings.ToLower(strings.TrimSpace(loc.mimeType)),
				b64Len: loc.b64Len,
			}
			mayHaveDup := bucketCounts[bkey] >= 2
			var dkey [32]byte
			if mayHaveDup {
				dkey = computeMediaDedupKey(loc)
				if seenActiveKeys == nil {
					seenActiveKeys = make(map[[32]byte]struct{})
				}
			}

			if loc.contentIdx == lastContentIdx && !keptAtLeastOneInLastContent {
				keptAtLeastOneInLastContent = true
				activeRetainedBytes += loc.b64Len
				if mayHaveDup {
					seenActiveKeys[dkey] = struct{}{}
				}
				continue
			}

			if mayHaveDup {
				if _, dup := seenActiveKeys[dkey]; dup {
					recordEviction(idx, true)
					continue
				}
			}

			if opts.OffloadTurnBudget > 0 && activeRetainedBytes > 0 && activeRetainedBytes+loc.b64Len > opts.OffloadTurnBudget {
				recordEviction(idx, false)
				continue
			}

			activeRetainedBytes += loc.b64Len
			if mayHaveDup {
				seenActiveKeys[dkey] = struct{}{}
			}
		}
	}

	if removedCount == 0 && trimmedCount == 0 {
		return MediaProcessResult{
			Body:          raw,
			TrimCacheHits: trimCacheHits,
		}
	}

	frEvictSet := map[partCoord]map[int]mediaLocation{}
	directEvict := map[partCoord]mediaLocation{}
	frTrimSet := map[partCoord]map[int]trimmedPartSpec{}
	directTrim := map[partCoord]trimmedPartSpec{}
	dirtyContents := map[int]bool{}

	for _, loc := range locations {
		if !loc.evicted && loc.trim == nil {
			continue
		}
		dirtyContents[loc.contentIdx] = true
		coord := partCoord{ci: loc.contentIdx, pi: loc.partIdx}
		if loc.evicted {
			if loc.funcPartIdx < 0 {
				directEvict[coord] = loc
			} else {
				if frEvictSet[coord] == nil {
					frEvictSet[coord] = map[int]mediaLocation{}
				}
				frEvictSet[coord][loc.funcPartIdx] = loc
			}
			continue
		}
		if loc.funcPartIdx < 0 {
			directTrim[coord] = *loc.trim
		} else {
			if frTrimSet[coord] == nil {
				frTrimSet[coord] = map[int]trimmedPartSpec{}
			}
			frTrimSet[coord][loc.funcPartIdx] = *loc.trim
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

func decodeJSONBytesFast(raw json.RawMessage, unescaped bool) ([]byte, bool) {
	if unescaped && len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return raw[1 : len(raw)-1], true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, false
	}
	return []byte(s), true
}

func computeMediaDedupKey(loc *mediaLocation) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(loc.mimeType))))
	_, _ = h.Write([]byte{0})
	if loc.trim != nil {
		_, _ = h.Write([]byte(loc.trim.trimmedB64))
	} else if decoded, ok := decodeJSONBytesFast(loc.dataRaw, loc.dataUnescaped); ok {
		_, _ = h.Write(decoded)
	} else {
		_, _ = h.Write(loc.dataRaw)
	}
	_, _ = h.Write([]byte{0})
	// Include companion metadata keys in deterministic sorted order. For trimmed videos
	// whose startOffset/endOffset will be stripped on serialization, hash only the
	// surviving post-trim metadata so format-equivalent slices (e.g. "1s" vs "1.000s")
	// deduplicate cleanly while untrimmed slices with different offsets never merge.
	var presentKeys []string
	for _, mk := range companionMediaMetadataKeys {
		if _, ok := loc.partMap[mk]; ok {
			presentKeys = append(presentKeys, mk)
		}
	}
	slices.Sort(presentKeys)
	for _, mk := range presentKeys {
		if loc.trim != nil && loc.trim.stripOffsets && mk == loc.trim.metaKey {
			var remKeys []string
			for k := range loc.trim.metaMap {
				if !isVideoOffsetKey(k) {
					remKeys = append(remKeys, k)
				}
			}
			if len(remKeys) == 0 {
				continue
			}
			slices.Sort(remKeys)
			_, _ = h.Write([]byte("videoMetadata="))
			for _, k := range remKeys {
				_, _ = h.Write([]byte(k))
				_, _ = h.Write([]byte{'='})
				_, _ = h.Write(loc.trim.metaMap[k])
				_, _ = h.Write([]byte{0})
			}
			continue
		}
		_, _ = h.Write([]byte(mk))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write(loc.partMap[mk])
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

type turnTracker struct {
	currentTurn          int
	sawModelTurnResponse bool
}

func newTurnTracker() turnTracker {
	return turnTracker{currentTurn: -1}
}

func (t *turnTracker) needUserPromptCheck(isUserRole bool) bool {
	return isUserRole && t.currentTurn >= 0 && t.sawModelTurnResponse
}

func (t *turnTracker) advance(isUserRole, isModelRole, hasFuncCall, hasFuncResp bool, parts []map[string]json.RawMessage) {
	if isModelRole {
		if (hasFuncCall && hasFunctionCallPart(parts)) ||
			(hasFuncResp && hasFunctionResponsePart(parts) && !hasNonFunctionResponsePart(parts)) {
			t.sawModelTurnResponse = false
		} else {
			t.sawModelTurnResponse = true
		}
	} else if isUserRole {
		if t.currentTurn < 0 {
			t.currentTurn = 0
		} else if t.sawModelTurnResponse && hasNonFunctionResponsePart(parts) {
			t.currentTurn++
			t.sawModelTurnResponse = false
		}
	} else if t.currentTurn < 0 {
		t.currentTurn = 0
	}
}

func (t *turnTracker) totalTurns() int {
	return t.currentTurn + 1
}

// unwrapRequestEnvelope extracts contents from either a Cloud Code v1internal
// {"request":{"contents":[...]}} envelope or a direct Gemini API {"contents":[...]}.
func unwrapRequestEnvelope(raw []byte, matchNeedle func([]byte) bool) (top, reqMap map[string]json.RawMessage, rawContents []json.RawMessage, wrappedInRequest bool, ok bool) {
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, nil, nil, false, false
	}
	if reqRaw, hasReq := top["request"]; hasReq && matchNeedle(reqRaw) {
		if err := json.Unmarshal(reqRaw, &reqMap); err == nil && reqMap["contents"] != nil {
			wrappedInRequest = true
		}
	}
	if !wrappedInRequest {
		if top["contents"] == nil || !matchNeedle(top["contents"]) {
			return nil, nil, nil, false, false
		}
		reqMap = top
	}
	if err := json.Unmarshal(reqMap["contents"], &rawContents); err != nil || len(rawContents) == 0 {
		return nil, nil, nil, false, false
	}
	return top, reqMap, rawContents, wrappedInRequest, true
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

func hasFunctionResponseNeedle(b []byte) bool {
	return bytes.Contains(b, needleFuncRespCamel) || bytes.Contains(b, needleFuncRespSnake)
}

func hasFunctionCallPart(parts []map[string]json.RawMessage) bool {
	for _, p := range parts {
		if _, _, ok := lookupEitherKey(p, "functionCall", "function_call"); ok {
			return true
		}
	}
	return false
}

func hasFunctionResponsePart(parts []map[string]json.RawMessage) bool {
	for _, p := range parts {
		if _, _, ok := lookupEitherKey(p, "functionResponse", "function_response"); ok {
			return true
		}
	}
	return false
}

func hasNonFunctionResponsePart(parts []map[string]json.RawMessage) bool {
	for _, p := range parts {
		if _, _, isFR := lookupEitherKey(p, "functionResponse", "function_response"); !isFR {
			return true
		}
	}
	return false
}

// measureJSONString returns the decoded byte length of a JSON string without
// allocating a multi-megabyte heap string on clean base64 payloads.
func measureJSONString(raw json.RawMessage) (n int, unescaped bool, ok bool) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, false, false
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && bytes.IndexByte(raw[1:len(raw)-1], '\\') < 0 {
		return len(raw) - 2, true, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, false, false
	}
	return len(s), false, true
}

func inspectInlineBlob(partMap map[string]json.RawMessage) (mimeType string, b64Len int, dataRaw json.RawMessage, dataUnescaped bool, ok bool) {
	_, blobRaw, exists := lookupEitherKey(partMap, "inlineData", "inline_data")
	if !exists {
		return "", 0, nil, false, false
	}
	var blob struct {
		MimeType  string          `json:"mimeType"`
		MimeSnake string          `json:"mime_type"`
		Data      json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(blobRaw, &blob); err != nil || len(blob.Data) == 0 {
		return "", 0, nil, false, false
	}
	n, unescaped, valid := measureJSONString(blob.Data)
	if !valid || n <= 0 {
		return "", 0, nil, false, false
	}
	return cmp.Or(blob.MimeType, blob.MimeSnake, "application/octet-stream"), n, blob.Data, unescaped, true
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
