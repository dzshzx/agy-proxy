package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
)

const (
	FetchAvailableModelsSuffix = ":fetchAvailableModels"
	DefaultTierMaxResponseBody = 16 << 20 // 16 MiB safety cap for fetchAvailableModels JSON
)

// TierOverrides specifies ordered preferred model IDs to prepend to each
// tieredModelIds list returned by /v1internal:fetchAvailableModels.
// Cloud-returned fallback entries are preserved after the prepended IDs.
type TierOverrides struct {
	Pro       []string `json:"pro,omitempty"`
	Flash     []string `json:"flash,omitempty"`
	FlashLite []string `json:"flash_lite,omitempty"`
}

func (t TierOverrides) Enabled() bool {
	return len(t.Pro) > 0 || len(t.Flash) > 0 || len(t.FlashLite) > 0
}

func (t TierOverrides) Equal(other TierOverrides) bool {
	return slices.Equal(t.Pro, other.Pro) &&
		slices.Equal(t.Flash, other.Flash) &&
		slices.Equal(t.FlashLite, other.FlashLite)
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
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" || slices.Contains(out, id) {
			continue
		}
		out = append(out, id)
	}
	return out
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

// RewriteFetchAvailableModels prepends configured tier model IDs to the corresponding
// tieredModelIds arrays in a /v1internal:fetchAvailableModels JSON response, keeping
// the original cloud-returned entries as deduplicated fallbacks.
// Only model IDs present in the response's "models" catalog are applied so typos or
// retired model IDs cannot break subagent tier resolution.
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
	var models map[string]json.RawMessage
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

	changed := false
	for _, sp := range specs {
		if len(sp.wanted) == 0 {
			continue
		}
		validWanted := make([]string, 0, len(sp.wanted))
		for _, id := range sp.wanted {
			if _, exists := models[id]; exists {
				validWanted = append(validWanted, id)
			}
		}
		if len(validWanted) == 0 {
			continue
		}

		var existing []string
		if rawList, exists := tiers[sp.jsonKey]; exists {
			if err := json.Unmarshal(rawList, &existing); err != nil {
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

		encoded, err := marshalCompactNoEscapeWithCap(merged, 256)
		if err != nil {
			continue
		}
		tiers[sp.jsonKey] = encoded
		changed = true
	}

	if !changed {
		return TierRewriteResult{Body: body}
	}

	encodedTiers, err := marshalCompactNoEscapeWithCap(tiers, len(rawTiers)+128)
	if err != nil {
		return TierRewriteResult{Body: body}
	}
	root["tieredModelIds"] = encodedTiers

	out, err := marshalCompactNoEscapeWithCap(root, len(body)+128)
	if err != nil {
		return TierRewriteResult{Body: body}
	}
	return TierRewriteResult{Body: out, Rewritten: true}
}

func gunzipWithLimit(compressed []byte, maxBytes int64) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gr.Close() }()

	var out bytes.Buffer
	if _, err := out.ReadFrom(io.LimitReader(gr, maxBytes+1)); err != nil {
		return nil, err
	}
	if int64(out.Len()) > maxBytes {
		return nil, fmt.Errorf("gunzipped response exceeds %d bytes", maxBytes)
	}
	return out.Bytes(), nil
}
