package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	DefaultDedupToolMinBytes      = 4096
	DefaultDedupToolMinSavedBytes = 8192

	cacheHorizonTurns            int64 = 12
	cacheReadRatePercent         int64 = 10
	cacheWriteRatePercent        int64 = 125
	cacheReadSavingsWeight       int64 = cacheHorizonTurns * cacheReadRatePercent
	cacheWritePremiumRatePercent int64 = cacheWriteRatePercent - cacheReadRatePercent
)

var readFileHeaderRe = regexp.MustCompile(`^Showing lines (\d+)-(\d+) of (\d+)$`)

var writeToolNames = map[string]struct{}{
	"edit_file":                  {},
	"write_file":                 {},
	"write_to_file":              {},
	"replace_file_content":       {},
	"multi_replace_file_content": {},
	"mcp_agy-fast_apply_edits":   {},
}

type ToolDedupOptions struct {
	KeepTurns     int
	MinBytes      int
	MinSavedBytes int
}

type ToolDedupResult struct {
	Body            []byte
	Rewritten       bool
	SupersededItems int
	SavedBytes      int64
}

type toolCallRecord struct {
	name     string
	id       string
	args     map[string]json.RawMessage
	consumed bool
}

type lineRange struct {
	start int
	end   int
	valid bool
}

type readEvent struct {
	contentIdx int
	turnIdx    int
	rng        lineRange
}

type readCandidate struct {
	contentIdx     int
	partIdx        int
	turnIdx        int
	frKey          string
	frMap          map[string]json.RawMessage
	respMap        map[string]json.RawMessage
	textKey        string
	normPath       string
	rng            lineRange
	origTextLen    int
	origRawLen     int
	placeholder    string
	savedBytes     int64
	firstTriggerCI int
	byRead         bool
	byWrite        bool
}

// DedupSupersededTools deterministically replaces historical read_file responses
// whose exact normalized path (and line range, for rereads) is superseded by a
// non-error read_file or allowlisted write tool in a strictly later turn.
// Rewriting only proceeds when the earliest profitable candidate suffix clears
// the prompt-cache write/read breakeven gate.
func DedupSupersededTools(raw []byte, opts ToolDedupOptions) ToolDedupResult {
	if !hasFunctionResponseNeedle(raw) {
		return ToolDedupResult{Body: raw}
	}

	top, reqMap, rawContents, wrappedInRequest, ok := unwrapRequestEnvelope(raw, hasFunctionResponseNeedle)
	if !ok {
		return ToolDedupResult{Body: raw}
	}

	keepTurns := max(opts.KeepTurns, 1)
	minBytes := opts.MinBytes
	if minBytes <= 0 {
		minBytes = DefaultDedupToolMinBytes
	}
	minSaved := opts.MinSavedBytes
	if minSaved <= 0 {
		minSaved = DefaultDedupToolMinSavedBytes
	}

	parsedContents := make([]map[string]json.RawMessage, len(rawContents))
	parsedParts := make([][]map[string]json.RawMessage, len(rawContents))
	callsByID := map[string]*toolCallRecord{}
	callsByName := map[string][]*toolCallRecord{}
	readsByPath := map[string][]readEvent{}
	writesByPath := map[string][]readEvent{}
	var candidates []readCandidate

	turns := newTurnTracker()
	for ci, cRaw := range rawContents {
		var cMap map[string]json.RawMessage
		if err := json.Unmarshal(cRaw, &cMap); err != nil {
			return ToolDedupResult{Body: raw}
		}
		role := unquoteRoleOrText(cMap["role"])
		isUserRole := role == "user" || (ci == 0 && role == "")
		isModelRole := role == "model"
		hasFuncCall := hasFunctionCallNeedle(cRaw)
		hasFuncResp := hasFunctionResponseNeedle(cRaw)
		needPromptCheck := turns.needUserPromptCheck(isUserRole)

		var parts []map[string]json.RawMessage
		if hasFuncCall || hasFuncResp || needPromptCheck {
			if err := json.Unmarshal(cMap["parts"], &parts); err != nil {
				if hasFuncResp {
					return ToolDedupResult{Body: raw}
				}
				parts = nil
			}
		}

		turns.advance(isUserRole, isModelRole, isModelRole && hasFuncCall, isModelRole && hasFuncResp, parts)
		if !hasFuncCall && !hasFuncResp || len(parts) == 0 {
			continue
		}

		parsedContents[ci] = cMap
		parsedParts[ci] = parts

		for pi, pm := range parts {
			if _, fcRaw, hasFC := lookupEitherKey(pm, "functionCall", "function_call"); hasFC {
				if rec, ok := parseToolCall(fcRaw); ok {
					if rec.id != "" {
						callsByID[rec.id] = rec
					}
					if rec.name != "" {
						callsByName[rec.name] = append(callsByName[rec.name], rec)
					}
				}
			}

			frKey, frRaw, hasFR := lookupEitherKey(pm, "functionResponse", "function_response")
			if !hasFR {
				continue
			}
			frMap, respMap, name, id, isErr, ok := parseToolResponse(frRaw)
			if !ok {
				continue
			}
			call := pairToolCall(callsByID, callsByName, name, id)
			toolName := name
			if call != nil && call.name != "" {
				toolName = call.name
			}
			if isErr || call == nil {
				continue
			}

			if _, isWrite := writeToolNames[toolName]; isWrite {
				for _, p := range extractWritePaths(toolName, call.args) {
					writesByPath[p] = append(writesByPath[p], readEvent{
						contentIdx: ci,
						turnIdx:    turns.currentTurn,
					})
				}
				continue
			}

			if toolName != "read_file" || hasMediaNeedle(frRaw) || respMap == nil {
				continue
			}
			normPath := normalizeToolPath(lookupStringArg(call.args, "Path", "path"))
			if normPath == "" {
				continue
			}
			textKey, textRaw, text, hasText := selectPrimaryResponseText(respMap)
			if !hasText {
				continue
			}
			rng := extractReadRange(text, call.args)
			if rng.valid {
				readsByPath[normPath] = append(readsByPath[normPath], readEvent{
					contentIdx: ci,
					turnIdx:    turns.currentTurn,
					rng:        rng,
				})
			}
			if len(text) < minBytes {
				continue
			}
			candidates = append(candidates, readCandidate{
				contentIdx:  ci,
				partIdx:     pi,
				turnIdx:     turns.currentTurn,
				frKey:       frKey,
				frMap:       frMap,
				respMap:     respMap,
				textKey:     textKey,
				normPath:    normPath,
				rng:         rng,
				origTextLen: len(text),
				origRawLen:  len(textRaw),
			})
		}
	}

	if len(candidates) == 0 {
		return ToolDedupResult{Body: raw}
	}

	activeStartTurn := max(turns.totalTurns()-keepTurns, 0)
	var eligible []readCandidate
	for i := range candidates {
		c := &candidates[i]
		if c.turnIdx >= activeStartTurn {
			continue
		}
		firstTrigger := -1
		for _, wr := range writesByPath[c.normPath] {
			if wr.turnIdx > c.turnIdx {
				c.byWrite = true
				if firstTrigger < 0 || wr.contentIdx < firstTrigger {
					firstTrigger = wr.contentIdx
				}
				break
			}
		}
		if c.rng.valid {
			for _, rd := range readsByPath[c.normPath] {
				if rd.turnIdx > c.turnIdx && rd.rng.start <= c.rng.start && rd.rng.end >= c.rng.end {
					c.byRead = true
					if firstTrigger < 0 || rd.contentIdx < firstTrigger {
						firstTrigger = rd.contentIdx
					}
					break
				}
			}
		}
		if !c.byRead && !c.byWrite || firstTrigger < 0 {
			continue
		}
		c.firstTriggerCI = firstTrigger
		if c.rng.valid {
			c.placeholder = fmt.Sprintf("[Superseded read_file (%s, lines %d-%d, %d bytes) - newer read/edit in later turn; re-read if needed]",
				c.normPath, c.rng.start, c.rng.end, c.origTextLen)
		} else {
			c.placeholder = fmt.Sprintf("[Superseded read_file (%s, %d bytes) - newer edit in later turn; re-read if needed]",
				c.normPath, c.origTextLen)
		}
		encPH, err := marshalCompactNoEscapeWithCap(c.placeholder, len(c.placeholder)+8)
		if err != nil || len(encPH) >= c.origRawLen {
			continue
		}
		c.savedBytes = int64(c.origRawLen - len(encPH))
		eligible = append(eligible, *c)
	}
	if len(eligible) == 0 {
		return ToolDedupResult{Body: raw}
	}

	committed := selectProfitableMonotonic(rawContents, eligible, int64(minSaved))
	dirtyContents := map[int]bool{}
	byCoord := map[partCoord]readCandidate{}
	superseded := 0
	for i, c := range eligible {
		if !committed[i] {
			continue
		}
		dirtyContents[c.contentIdx] = true
		byCoord[partCoord{ci: c.contentIdx, pi: c.partIdx}] = c
		superseded++
	}
	if superseded == 0 {
		return ToolDedupResult{Body: raw}
	}

	outContents := make([]any, len(rawContents))
	for ci, cRaw := range rawContents {
		if !dirtyContents[ci] {
			outContents[ci] = cRaw
			continue
		}
		parts := parsedParts[ci]
		outParts := make([]any, len(parts))
		for pi, pm := range parts {
			cand, replace := byCoord[partCoord{ci: ci, pi: pi}]
			if !replace {
				outParts[pi] = pm
				continue
			}
			respOut := make(map[string]any, len(cand.respMap))
			for k, v := range cand.respMap {
				respOut[k] = v
			}
			respOut[cand.textKey] = cand.placeholder

			frOut := make(map[string]any, len(cand.frMap))
			for k, v := range cand.frMap {
				frOut[k] = v
			}
			frOut["response"] = respOut

			partOut := make(map[string]any, len(pm))
			for k, v := range pm {
				partOut[k] = v
			}
			partOut[cand.frKey] = frOut
			outParts[pi] = partOut
		}
		contentOut := make(map[string]any, len(parsedContents[ci]))
		for k, v := range parsedContents[ci] {
			contentOut[k] = v
		}
		contentOut["parts"] = outParts
		outContents[ci] = contentOut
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
		return ToolDedupResult{Body: raw}
	}
	var saved int64
	if len(raw) > len(out) {
		saved = int64(len(raw) - len(out))
	}
	return ToolDedupResult{
		Body:            out,
		Rewritten:       true,
		SupersededItems: superseded,
		SavedBytes:      saved,
	}
}

func selectProfitableMonotonic(rawContents []json.RawMessage, eligible []readCandidate, minSaved int64) []bool {
	prefixRaw := make([]int64, len(rawContents)+1)
	for i, cRaw := range rawContents {
		prefixRaw[i+1] = prefixRaw[i] + int64(len(cRaw))
	}

	checkpoints := make([]int, 0, len(eligible))
	for _, c := range eligible {
		checkpoints = append(checkpoints, c.firstTriggerCI)
	}
	slices.Sort(checkpoints)
	checkpoints = slices.Compact(checkpoints)

	committed := make([]bool, len(eligible))
	for _, cp := range checkpoints {
		uniqueStarts := make([]int, 0, len(eligible))
		for i, c := range eligible {
			if !committed[i] && c.firstTriggerCI <= cp {
				uniqueStarts = append(uniqueStarts, c.contentIdx)
			}
		}
		if len(uniqueStarts) == 0 {
			continue
		}
		slices.Sort(uniqueStarts)
		uniqueStarts = slices.Compact(uniqueStarts)

		for _, startCI := range uniqueStarts {
			var saved, alreadySaved int64
			for i, c := range eligible {
				if c.contentIdx < startCI || c.contentIdx > cp {
					continue
				}
				if committed[i] {
					alreadySaved += c.savedBytes
				} else if c.firstTriggerCI <= cp {
					saved += c.savedBytes
				}
			}
			tail := (prefixRaw[cp+1] - prefixRaw[startCI]) - alreadySaved
			if saved >= minSaved && tail >= saved && saved*cacheReadSavingsWeight > (tail-saved)*cacheWritePremiumRatePercent {
				for i, c := range eligible {
					if !committed[i] && c.contentIdx >= startCI && c.firstTriggerCI <= cp {
						committed[i] = true
					}
				}
				break
			}
		}
	}
	return committed
}

func parseToolCall(fcRaw json.RawMessage) (*toolCallRecord, bool) {
	var fc struct {
		Name string                     `json:"name"`
		ID   string                     `json:"id"`
		Args map[string]json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(fcRaw, &fc); err != nil {
		return nil, false
	}
	if fc.Name == "" && fc.ID == "" {
		return nil, false
	}
	return &toolCallRecord{name: fc.Name, id: fc.ID, args: fc.Args}, true
}

func parseToolResponse(frRaw json.RawMessage) (frMap, respMap map[string]json.RawMessage, name, id string, isErr, ok bool) {
	if err := json.Unmarshal(frRaw, &frMap); err != nil {
		return nil, nil, "", "", false, false
	}
	name = unquoteRoleOrText(frMap["name"])
	id = unquoteRoleOrText(frMap["id"])
	if respRaw, hasResp := frMap["response"]; hasResp {
		_ = json.Unmarshal(respRaw, &respMap)
	}
	isErr = isErrorToolResponse(frMap, respMap)
	return frMap, respMap, name, id, isErr, name != "" || id != ""
}

func isErrorToolResponse(frMap, respMap map[string]json.RawMessage) bool {
	if hasTruthyErrorField(frMap) {
		return true
	}
	if respMap == nil {
		return false
	}
	if hasTruthyErrorField(respMap) {
		return true
	}
	for _, k := range []string{"success", "ok"} {
		if raw, ok := respMap[k]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("false")) {
			return true
		}
	}
	if statusRaw, ok := respMap["status"]; ok {
		s := strings.ToLower(strings.TrimSpace(unquoteRoleOrText(statusRaw)))
		if s == "error" || s == "failed" {
			return true
		}
	}
	return false
}

func hasTruthyErrorField(m map[string]json.RawMessage) bool {
	for _, k := range []string{"isError", "is_error"} {
		if raw, ok := m[k]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("true")) {
			return true
		}
	}
	raw, ok := m["error"]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) ||
		bytes.Equal(trimmed, []byte("false")) || bytes.Equal(trimmed, []byte(`""`)) {
		return false
	}
	return true
}

func pairToolCall(callsByID map[string]*toolCallRecord, callsByName map[string][]*toolCallRecord, name, id string) *toolCallRecord {
	if id != "" {
		if rec, ok := callsByID[id]; ok && !rec.consumed && (name == "" || rec.name == "" || rec.name == name) {
			rec.consumed = true
			return rec
		}
	}
	if name == "" {
		return nil
	}
	for _, rec := range callsByName[name] {
		if !rec.consumed && (id == "" || rec.id == "") {
			rec.consumed = true
			return rec
		}
	}
	return nil
}

func selectPrimaryResponseText(respMap map[string]json.RawMessage) (key string, raw json.RawMessage, text string, ok bool) {
	for _, k := range []string{"output", "result", "content"} {
		if r, exists := respMap[k]; exists {
			if s, valid := unmarshalJSONString(r); valid {
				return k, r, s, true
			}
		}
	}
	if len(respMap) == 1 {
		for k, r := range respMap {
			if s, valid := unmarshalJSONString(r); valid {
				return k, r, s, true
			}
		}
	}
	return "", nil, "", false
}

func unmarshalJSONString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", false
	}
	return s, true
}

func extractReadRange(text string, args map[string]json.RawMessage) lineRange {
	byteOffset, hasByteOffset := lookupIntArg(args, "ByteOffset", "byteOffset")
	if hasByteOffset && byteOffset != 0 {
		return lineRange{}
	}
	if raw, ok := lookupAnyKey(args, "ByteOffset", "byteOffset"); ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && !hasByteOffset {
		return lineRange{}
	}
	firstLine, _, _ := strings.Cut(text, "\n")
	firstLine = strings.TrimRight(firstLine, "\r")
	if m := readFileHeaderRe.FindStringSubmatch(firstLine); m != nil {
		a, errA := strconv.Atoi(m[1])
		b, errB := strconv.Atoi(m[2])
		n, errN := strconv.Atoi(m[3])
		if errA == nil && errB == nil && errN == nil && a > 0 && a <= b && b <= n {
			return lineRange{start: a, end: b, valid: true}
		}
		return lineRange{}
	}
	lowFirst := strings.ToLower(firstLine)
	if strings.HasPrefix(lowFirst, "partial read") ||
		strings.HasPrefix(lowFirst, "showing lines ") ||
		strings.Contains(lowFirst, "truncated") {
		return lineRange{}
	}
	start, hasStart := lookupIntArg(args, "StartLine", "startLine")
	end, hasEnd := lookupIntArg(args, "EndLine", "endLine")
	if hasStart && hasEnd && start > 0 && start <= end {
		return lineRange{start: start, end: end, valid: true}
	}
	return lineRange{}
}

func extractWritePaths(toolName string, args map[string]json.RawMessage) []string {
	if args == nil {
		return nil
	}
	if toolName == "mcp_agy-fast_apply_edits" {
		if raw, ok := args["dryRun"]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("true")) {
			return nil
		}
		cwd := strings.TrimSpace(lookupStringArg(args, "cwd", "Cwd"))
		var edits []struct {
			Path  string `json:"path"`
			PathU string `json:"Path"`
		}
		editsRaw, ok := args["edits"]
		if !ok || json.Unmarshal(editsRaw, &edits) != nil {
			return nil
		}
		var out []string
		for _, ed := range edits {
			ep := ed.Path
			if ep == "" {
				ep = ed.PathU
			}
			ep = strings.TrimSpace(ep)
			if ep == "" {
				continue
			}
			if cwd != "" && !isAbsToolPath(ep) {
				ep = cwd + "/" + ep
			}
			if np := normalizeToolPath(ep); np != "" {
				out = append(out, np)
			}
		}
		return out
	}
	var p string
	switch toolName {
	case "write_to_file", "replace_file_content", "multi_replace_file_content":
		p = lookupStringArg(args, "TargetFile", "Path", "path")
	default:
		p = lookupStringArg(args, "Path", "path", "TargetFile")
	}
	if np := normalizeToolPath(p); np != "" {
		return []string{np}
	}
	return nil
}

func normalizeToolPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, `\`, "/")
	cleaned := path.Clean(s)
	if cleaned == "" || cleaned == "." {
		return ""
	}
	if hasWindowsDrivePrefix(cleaned) {
		return strings.ToLower(cleaned[:1]) + cleaned[1:]
	}
	return cleaned
}

func isAbsToolPath(raw string) bool {
	s := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	return strings.HasPrefix(s, "/") || hasWindowsDrivePrefix(s)
}

func hasWindowsDrivePrefix(s string) bool {
	if len(s) < 3 || s[1] != ':' || s[2] != '/' {
		return false
	}
	c := s[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func lookupAnyKey(m map[string]json.RawMessage, keys ...string) (json.RawMessage, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v, true
		}
	}
	return nil, false
}

func lookupStringArg(m map[string]json.RawMessage, keys ...string) string {
	raw, ok := lookupAnyKey(m, keys...)
	if !ok {
		return ""
	}
	s, _ := unmarshalJSONString(raw)
	return s
}

func lookupIntArg(m map[string]json.RawMessage, keys ...string) (int, bool) {
	raw, ok := lookupAnyKey(m, keys...)
	if !ok {
		return 0, false
	}
	var n int
	if err := json.Unmarshal(bytes.TrimSpace(raw), &n); err != nil {
		return 0, false
	}
	return n, true
}
