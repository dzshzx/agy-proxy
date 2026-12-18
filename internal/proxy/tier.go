package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
)

const (
	FetchAvailableModelsSuffix = ":fetchAvailableModels"
	DefaultTierMaxResponseBody = 16 << 20 // 16 MiB safety cap for :fetchAvailableModels JSON
)

// TierOverrides specifies ordered preferred model IDs to prepend to each
// tieredModelIds list returned by :fetchAvailableModels responses.
// Cloud-returned fallback entries are preserved after the prepended IDs.
type TierOverrides struct {
	Pro       []string `json:"pro,omitempty"`
	Flash     []string `json:"flash,omitempty"`
	FlashLite []string `json:"flash_lite,omitempty"`
}

func (t TierOverrides) Enabled() bool {
	return len(t.Pro) > 0 || len(t.Flash) > 0 || len(t.FlashLite) > 0
}

func (t TierOverrides) IsZero() bool {
	return !t.Enabled()
}

func (t TierOverrides) Clone() TierOverrides {
	return TierOverrides{
		Pro:       slices.Clone(t.Pro),
		Flash:     slices.Clone(t.Flash),
		FlashLite: slices.Clone(t.FlashLite),
	}
}

func (t TierOverrides) Normalized() TierOverrides {
	return TierOverrides{
		Pro:       normalizeModelIDList(t.Pro),
		Flash:     normalizeModelIDList(t.Flash),
		FlashLite: normalizeModelIDList(t.FlashLite),
	}
}

func (t TierOverrides) Summary() string {
	var parts []string
	if len(t.Pro) > 0 {
		parts = append(parts, "pro="+strings.Join(t.Pro, ","))
	}
	if len(t.Flash) > 0 {
		parts = append(parts, "flash="+strings.Join(t.Flash, ","))
	}
	if len(t.FlashLite) > 0 {
		parts = append(parts, "flash_lite="+strings.Join(t.FlashLite, ","))
	}
	return strings.Join(parts, " ")
}

// ParseTierModelList parses a comma-separated list of model IDs, trimming whitespace,
// dropping empty entries, and deduplicating while preserving order.
func ParseTierModelList(raw string) []string {
	return normalizeModelIDList([]string{raw})
}

func normalizeModelIDList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	var out []string
	for _, raw := range in {
		for part := range strings.SplitSeq(raw, ",") {
			id := strings.TrimSpace(part)
			if id == "" || slices.Contains(out, id) {
				continue
			}
			out = append(out, id)
		}
	}
	return out
}

func IsFetchAvailableModelsPath(path string) bool {
	return strings.HasSuffix(path, FetchAvailableModelsSuffix)
}

type TierRewriteResult struct {
	Body      []byte
	Rewritten bool
}

type discardJSON struct{}

func (*discardJSON) UnmarshalJSON([]byte) error { return nil }

// RewriteFetchAvailableModels prepends configured tier model IDs to the corresponding
// tieredModelIds arrays in a :fetchAvailableModels JSON response, keeping
// the original cloud-returned entries as deduplicated fallbacks.
// Only model IDs present (and non-null) in the response's "models" catalog are applied
// so typos or retired model IDs cannot break subagent tier resolution.
func RewriteFetchAvailableModels(body []byte, overrides TierOverrides) TierRewriteResult {
	norm := overrides.Normalized()
	if !norm.Enabled() || len(body) == 0 {
		return TierRewriteResult{Body: body}
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || len(root) == 0 {
		return TierRewriteResult{Body: body}
	}

	rawModels, ok := root["models"]
	if !ok {
		return TierRewriteResult{Body: body}
	}
	var models map[string]*discardJSON
	if err := json.Unmarshal(rawModels, &models); err != nil || len(models) == 0 {
		return TierRewriteResult{Body: body}
	}

	rawTiers, ok := root["tieredModelIds"]
	if !ok {
		return TierRewriteResult{Body: body}
	}
	var tiers map[string]json.RawMessage
	if err := json.Unmarshal(rawTiers, &tiers); err != nil || tiers == nil {
		return TierRewriteResult{Body: body}
	}

	specs := []struct {
		jsonKey string
		wanted  []string
	}{
		{"pro", norm.Pro},
		{"flash", norm.Flash},
		{"flashLite", norm.FlashLite},
	}

	var updatedTiers map[string][]string
	for _, sp := range specs {
		if len(sp.wanted) == 0 {
			continue
		}
		validWanted := make([]string, 0, len(sp.wanted))
		for _, id := range sp.wanted {
			if models[id] != nil {
				validWanted = append(validWanted, id)
			}
		}
		if len(validWanted) == 0 {
			continue
		}

		var existing []string
		if rawList, exists := tiers[sp.jsonKey]; exists {
			if bytes.Equal(bytes.TrimSpace(rawList), []byte("null")) {
				continue
			}
			var nullable []*string
			if err := json.Unmarshal(rawList, &nullable); err != nil {
				continue
			}
			hasNullElem := false
			existing = make([]string, 0, len(nullable))
			for _, elem := range nullable {
				if elem == nil {
					hasNullElem = true
					break
				}
				existing = append(existing, *elem)
			}
			if hasNullElem {
				continue
			}
		}

		merged := make([]string, 0, len(validWanted)+len(existing))
		merged = append(merged, validWanted...)
		for _, id := range existing {
			if !slices.Contains(merged, id) {
				merged = append(merged, id)
			}
		}
		if slices.Equal(existing, merged) {
			continue
		}

		if updatedTiers == nil {
			updatedTiers = make(map[string][]string, len(specs))
		}
		updatedTiers[sp.jsonKey] = merged
	}

	if len(updatedTiers) == 0 {
		return TierRewriteResult{Body: body}
	}

	outTiers := make(map[string]any, len(tiers)+len(updatedTiers))
	for k, v := range tiers {
		outTiers[k] = v
	}
	for k, merged := range updatedTiers {
		outTiers[k] = merged
	}
	outRoot := make(map[string]any, len(root))
	for k, v := range root {
		outRoot[k] = v
	}
	outRoot["tieredModelIds"] = outTiers

	out, err := marshalCompactNoEscapeWithCap(outRoot, len(body)+128)
	if err != nil {
		return TierRewriteResult{Body: body}
	}
	return TierRewriteResult{Body: out, Rewritten: true}
}

func readWithLimit(r io.Reader, maxBytes, growHint int64) (data []byte, exceeded bool, err error) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	var buf bytes.Buffer
	maxGrow := min(maxBytes, int64(math.MaxInt-bytes.MinRead))
	if growHint > 0 && maxGrow > 0 {
		buf.Grow(int(min(growHint, maxGrow)) + bytes.MinRead)
	}
	limit := maxBytes + 1
	if maxBytes == math.MaxInt64 {
		limit = math.MaxInt64
	}
	if _, err := buf.ReadFrom(io.LimitReader(r, limit)); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), int64(buf.Len()) > maxBytes, nil
}

func gunzipWithLimit(compressed []byte, maxBytes int64) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gr.Close() }()

	var growHint int64
	if len(compressed) > 0 {
		growHint = min(int64(len(compressed))*4, maxBytes, 1<<20)
	}
	out, exceeded, err := readWithLimit(gr, maxBytes, growHint)
	if err != nil {
		return nil, err
	}
	if exceeded {
		return nil, fmt.Errorf("gunzipped response exceeds %d bytes", maxBytes)
	}
	return out, nil
}
