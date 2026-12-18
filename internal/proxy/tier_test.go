package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestParseTierModelListAndNormalize(t *testing.T) {
	got := ParseTierModelList(" gemini-helium-tiered-high , , gemini-4-hydrogen-tiered-high, gemini-helium-tiered-high ")
	want := []string{"gemini-helium-tiered-high", "gemini-4-hydrogen-tiered-high"}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseTierModelList = %v, want %v", got, want)
	}
	if ParseTierModelList(" , ") != nil {
		t.Fatalf("expected nil for empty list")
	}

	ov := (TierOverrides{
		Flash: []string{" a, b ", "a"},
	}).Normalized()
	if !ov.Enabled() || !slices.Equal(ov.Flash, []string{"a", "b"}) || ov.Summary() != "flash=a,b" {
		t.Fatalf("unexpected normalized overrides: %+v (%q)", ov, ov.Summary())
	}
}

func TestRewriteFetchAvailableModels(t *testing.T) {
	sample := []byte(`{
		"defaultAgentModelId": "gemini-4-neon-high",
		"models": {
			"gemini-helium-tiered-xhigh": {"displayName": "Gemini Helium (XHigh)"},
			"gemini-4-hydrogen-tiered-xhigh": {"displayName": "Gemini 4 Hydrogen (XHigh)"},
			"gemini-4-hydrogen-tiered-high": {"displayName": "Gemini 4 Hydrogen (High)"},
			"gemini-helium-tiered-high": {"displayName": "Gemini Helium (High)"},
			"gemini-3.8-flash-tiered": {"model": "MODEL_PLACEHOLDER_M322"},
			"gemini-3.5-flash-lite": {"displayName": "Gemini 3.5 Flash Lite"},
			"gemini-helium-low": {"displayName": "Gemini Helium (Low)"}
		},
		"tieredModelIds": {
			"pro": ["gemini-helium-tiered-xhigh", "gemini-4-hydrogen-tiered-xhigh", "gemini-3.8-flash-tiered"],
			"flash": ["gemini-4-hydrogen-tiered-high", "gemini-helium-tiered-high", "gemini-3.8-flash-tiered"],
			"flashLite": ["gemini-3.5-flash-lite"]
		},
		"note": "a < b & c > d"
	}`)

	t.Run("prepend rank2 to flash and keep fallbacks", func(t *testing.T) {
		res := RewriteFetchAvailableModels(sample, TierOverrides{
			Flash: []string{"gemini-helium-tiered-high"},
		})
		if !res.Rewritten {
			t.Fatal("expected Rewritten=true")
		}
		if !bytes.Contains(res.Body, []byte(`"a < b & c > d"`)) {
			t.Fatalf("expected HTML characters unescaped, got %s", res.Body)
		}
		var parsed struct {
			DefaultAgentModelID string              `json:"defaultAgentModelId"`
			TieredModelIDs      map[string][]string `json:"tieredModelIds"`
		}
		if err := json.Unmarshal(res.Body, &parsed); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if parsed.DefaultAgentModelID != "gemini-4-neon-high" {
			t.Fatalf("unexpected defaultAgentModelId: %q", parsed.DefaultAgentModelID)
		}
		wantFlash := []string{"gemini-helium-tiered-high", "gemini-4-hydrogen-tiered-high", "gemini-3.8-flash-tiered"}
		if !slices.Equal(parsed.TieredModelIDs["flash"], wantFlash) {
			t.Fatalf("flash = %v, want %v", parsed.TieredModelIDs["flash"], wantFlash)
		}
		wantPro := []string{"gemini-helium-tiered-xhigh", "gemini-4-hydrogen-tiered-xhigh", "gemini-3.8-flash-tiered"}
		if !slices.Equal(parsed.TieredModelIDs["pro"], wantPro) {
			t.Fatalf("pro mutated unexpectedly: %v", parsed.TieredModelIDs["pro"])
		}
		if !slices.Equal(parsed.TieredModelIDs["flashLite"], []string{"gemini-3.5-flash-lite"}) {
			t.Fatalf("flashLite mutated unexpectedly: %v", parsed.TieredModelIDs["flashLite"])
		}
	})

	t.Run("prepend catalog model to flashLite and filter unknown ids", func(t *testing.T) {
		res := RewriteFetchAvailableModels(sample, TierOverrides{
			FlashLite: []string{"does-not-exist", "gemini-helium-low"},
		})
		if !res.Rewritten {
			t.Fatal("expected Rewritten=true")
		}
		var parsed struct {
			TieredModelIDs map[string][]string `json:"tieredModelIds"`
		}
		if err := json.Unmarshal(res.Body, &parsed); err != nil {
			t.Fatal(err)
		}
		wantLite := []string{"gemini-helium-low", "gemini-3.5-flash-lite"}
		if !slices.Equal(parsed.TieredModelIDs["flashLite"], wantLite) {
			t.Fatalf("flashLite = %v, want %v", parsed.TieredModelIDs["flashLite"], wantLite)
		}
	})

	t.Run("unknown only or already matching order is no-op", func(t *testing.T) {
		if res := RewriteFetchAvailableModels(sample, TierOverrides{Flash: []string{"unknown-model"}}); res.Rewritten {
			t.Fatal("expected no-op for unknown model ID")
		}
		if res := RewriteFetchAvailableModels(sample, TierOverrides{Pro: []string{"gemini-helium-tiered-xhigh"}}); res.Rewritten {
			t.Fatal("expected no-op when preferred model is already first")
		}
	})

	t.Run("missing sections or invalid json is no-op", func(t *testing.T) {
		ov := TierOverrides{Flash: []string{"gemini-helium-tiered-high"}}
		for _, bad := range [][]byte{
			[]byte(`not-json`),
			[]byte(`{"models":{},"tieredModelIds":{"flash":["a"]}}`),
			[]byte(`{"models":{"gemini-helium-tiered-high":{}}}`),
		} {
			if res := RewriteFetchAvailableModels(bad, ov); res.Rewritten {
				t.Fatalf("expected no-op for %s", bad)
			}
		}
	})
}

func TestProxyRewritesFetchAvailableModelsPlainAndGzip(t *testing.T) {
	catalogJSON := `{"models":{"gemini-4-hydrogen-tiered-high":{},"gemini-helium-tiered-high":{},"gemini-3.8-flash-tiered":{}},"tieredModelIds":{"flash":["gemini-4-hydrogen-tiered-high","gemini-helium-tiered-high","gemini-3.8-flash-tiered"]}}`

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Query().Get("mode") {
		case "gzip":
			var gz bytes.Buffer
			gw := gzip.NewWriter(&gz)
			_, _ = gw.Write([]byte(catalogJSON))
			_ = gw.Close()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gz.Bytes())
		case "error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(catalogJSON))
		case "br":
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write([]byte("raw-brotli-bytes"))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(catalogJSON))
		}
	}))
	defer upstream.Close()

	cfg := DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	upURL, err := ParseUpstreamURL(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.UpstreamURL = upURL
	cfg.TierOverrides = TierOverrides{
		Flash: []string{"gemini-helium-tiered-high"},
	}
	srv, err := Start(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	for _, mode := range []string{"plain", "gzip"} {
		resp, err := client.Post(srv.URL()+"/v1internal:fetchAvailableModels?mode="+mode, "application/json", bytes.NewReader([]byte(`{}`)))
		if err != nil {
			t.Fatalf("mode=%s request failed: %v", mode, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mode=%s status=%d", mode, resp.StatusCode)
		}
		if ce := resp.Header.Get("Content-Encoding"); ce != "" {
			t.Fatalf("mode=%s expected Content-Encoding cleared after rewrite, got %q", mode, ce)
		}
		var parsed struct {
			TieredModelIDs map[string][]string `json:"tieredModelIds"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("mode=%s invalid json: %v (body=%s)", mode, err, body)
		}
		want := []string{"gemini-helium-tiered-high", "gemini-4-hydrogen-tiered-high", "gemini-3.8-flash-tiered"}
		if !slices.Equal(parsed.TieredModelIDs["flash"], want) {
			t.Fatalf("mode=%s flash=%v, want %v", mode, parsed.TieredModelIDs["flash"], want)
		}
	}

	// Non-200 and unsupported Content-Encoding must pass through untouched.
	respErr, err := client.Post(srv.URL()+"/v1internal:fetchAvailableModels?mode=error", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	errBody, _ := io.ReadAll(respErr.Body)
	_ = respErr.Body.Close()
	if respErr.StatusCode != http.StatusInternalServerError || string(errBody) != catalogJSON {
		t.Fatalf("expected non-200 passthrough, got status=%d body=%s", respErr.StatusCode, errBody)
	}

	respBr, err := client.Post(srv.URL()+"/v1internal:fetchAvailableModels?mode=br", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	brBody, _ := io.ReadAll(respBr.Body)
	_ = respBr.Body.Close()
	if respBr.Header.Get("Content-Encoding") != "br" || string(brBody) != "raw-brotli-bytes" {
		t.Fatalf("expected br passthrough, got ce=%q body=%s", respBr.Header.Get("Content-Encoding"), brBody)
	}

	st := srv.Stats()
	if st.TierRewriteRequests != 2 {
		t.Fatalf("TierRewriteRequests = %d, want 2", st.TierRewriteRequests)
	}
	if !slices.Equal(st.TierOverrides.Flash, []string{"gemini-helium-tiered-high"}) {
		t.Fatalf("unexpected snapshot TierOverrides: %+v", st.TierOverrides)
	}
}
