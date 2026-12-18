package proxy_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/dzshzx/agy-proxy/internal/proxy"
)

func TestParseTierModelListAndNormalize(t *testing.T) {
	got := proxy.ParseTierModelList(" gemini-helium-tiered-high , , gemini-4-hydrogen-tiered-high, gemini-helium-tiered-high ")
	want := []string{"gemini-helium-tiered-high", "gemini-4-hydrogen-tiered-high"}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseTierModelList = %v, want %v", got, want)
	}
	if proxy.ParseTierModelList(" , ") != nil {
		t.Fatalf("expected nil for empty list")
	}

	ov := (proxy.TierOverrides{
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
		res := proxy.RewriteFetchAvailableModels(sample, proxy.TierOverrides{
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
		res := proxy.RewriteFetchAvailableModels(sample, proxy.TierOverrides{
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
		if res := proxy.RewriteFetchAvailableModels(sample, proxy.TierOverrides{Flash: []string{"unknown-model"}}); res.Rewritten {
			t.Fatal("expected no-op for unknown model ID")
		}
		if res := proxy.RewriteFetchAvailableModels(sample, proxy.TierOverrides{Pro: []string{"gemini-helium-tiered-xhigh"}}); res.Rewritten {
			t.Fatal("expected no-op when preferred model is already first")
		}
	})

	t.Run("missing sections, null entries, or invalid json is no-op", func(t *testing.T) {
		ov := proxy.TierOverrides{Flash: []string{"gemini-helium-tiered-high"}}
		for _, bad := range [][]byte{
			[]byte(`not-json`),
			[]byte(`{"models":{},"tieredModelIds":{"flash":["a"]}}`),
			[]byte(`{"models":{"gemini-helium-tiered-high":{}}}`),
			[]byte(`{"models":{"gemini-helium-tiered-high":null},"tieredModelIds":{"flash":["a"]}}`),
			[]byte(`{"models":{"gemini-helium-tiered-high":{}},"tieredModelIds":{"flash":null}}`),
			[]byte(`{"models":{"gemini-helium-tiered-high":{}},"tieredModelIds":{"flash":["a",null]}}`),
		} {
			if res := proxy.RewriteFetchAvailableModels(bad, ov); res.Rewritten {
				t.Fatalf("expected no-op for %s", bad)
			}
		}
	})

	t.Run("omitzero omits non-nil empty slices via IsZero", func(t *testing.T) {
		snap := proxy.Snapshot{
			Service:       "agy-proxy",
			TierOverrides: proxy.TierOverrides{Pro: []string{}},
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(`"tier_overrides"`)) {
			t.Fatalf("expected empty tier_overrides omitted, got %s", raw)
		}
	})
}

func TestProxyRewritesFetchAvailableModelsPlainAndGzip(t *testing.T) {
	catalogJSON := `{"models":{"gemini-4-hydrogen-tiered-high":{},"gemini-helium-tiered-high":{},"gemini-3.8-flash-tiered":{}},"tieredModelIds":{"flash":["gemini-4-hydrogen-tiered-high","gemini-helium-tiered-high","gemini-3.8-flash-tiered"]}}`

	var mu sync.Mutex
	var gotAcceptEncodings []string
	var gotIfNoneMatch []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		gotAcceptEncodings = append(gotAcceptEncodings, r.Header.Get("Accept-Encoding"))
		gotIfNoneMatch = append(gotIfNoneMatch, r.Header.Get("If-None-Match"))
		mu.Unlock()
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusOK)
			return
		}
		switch r.URL.Query().Get("mode") {
		case "gzip":
			var gz bytes.Buffer
			gw := gzip.NewWriter(&gz)
			_, _ = gw.Write([]byte(catalogJSON))
			_ = gw.Close()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("ETag", `"v1-gz"`)
			w.Header().Set("Content-Digest", "sha-256=:abc:")
			_, _ = w.Write(gz.Bytes())
		case "gzip_noop":
			noopJSON := `{"models":{"gemini-helium-tiered-high":{}},"tieredModelIds":{"flash":["gemini-helium-tiered-high"]}}`
			var gz bytes.Buffer
			gw := gzip.NewWriter(&gz)
			_, _ = gw.Write([]byte(noopJSON))
			_ = gw.Close()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("ETag", `"v1-noop"`)
			_, _ = w.Write(gz.Bytes())
		case "error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(catalogJSON))
		case "br":
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write([]byte("raw-brotli-bytes"))
		case "multi_ce":
			w.Header().Add("Content-Encoding", "gzip")
			w.Header().Add("Content-Encoding", "br")
			_, _ = w.Write([]byte("multi-encoded-bytes"))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"v1-plain"`)
			_, _ = w.Write([]byte(catalogJSON))
		}
	}))
	defer upstream.Close()

	srv := startTestProxy(t, func(c *proxy.Config) {
		c.TierOverrides = proxy.TierOverrides{
			Flash: []string{"gemini-helium-tiered-high"},
		}
	}, upstream.URL)

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	acceptCases := []struct {
		mode       string
		inAccept   string
		wantAccept string
	}{
		{"plain", "br, deflate", "identity"},
		{"gzip", "br, gzip, zstd", "gzip"},
		{"plain", "gzip;q=0", "identity"},
		{"plain", "gzip;q\t=\t0", "identity"},
		{"plain", "gzip;barq=0", "gzip"},
		{"plain", "gzip;q=0.5;q=0", "identity"},
		{"plain", "gzip, gzip;q=0", "identity"},
		{"plain", "x-gzip", "gzip"},
		{"plain", "*", "gzip"},
		{"plain", "*;q=0", "identity"},
	}
	wantAE := make([]string, 0, len(acceptCases))
	for _, tc := range acceptCases {
		wantAE = append(wantAE, tc.wantAccept)
		req, err := http.NewRequest(http.MethodPost, srv.URL()+"/v1internal:fetchAvailableModels?mode="+tc.mode, bytes.NewReader([]byte(`{}`)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", tc.inAccept)
		req.Header.Set("If-None-Match", `"cached-old"`)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("mode=%s accept=%q request failed: %v", tc.mode, tc.inAccept, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mode=%s status=%d", tc.mode, resp.StatusCode)
		}
		if ce := resp.Header.Get("Content-Encoding"); ce != "" {
			t.Fatalf("mode=%s expected Content-Encoding cleared after rewrite, got %q", tc.mode, ce)
		}
		if etag := resp.Header.Get("ETag"); etag != "" {
			t.Fatalf("mode=%s expected ETag cleared after rewrite, got %q", tc.mode, etag)
		}
		if dig := resp.Header.Get("Content-Digest"); dig != "" {
			t.Fatalf("mode=%s expected Content-Digest cleared after rewrite, got %q", tc.mode, dig)
		}
		var parsed struct {
			TieredModelIDs map[string][]string `json:"tieredModelIds"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("mode=%s invalid json: %v (body=%s)", tc.mode, err, body)
		}
		want := []string{"gemini-helium-tiered-high", "gemini-4-hydrogen-tiered-high", "gemini-3.8-flash-tiered"}
		if !slices.Equal(parsed.TieredModelIDs["flash"], want) {
			t.Fatalf("mode=%s flash=%v, want %v", tc.mode, parsed.TieredModelIDs["flash"], want)
		}
	}

	mu.Lock()
	gotAE := slices.Clone(gotAcceptEncodings)
	gotINM := slices.Clone(gotIfNoneMatch)
	mu.Unlock()
	if !slices.Equal(gotAE, wantAE) {
		t.Fatalf("outbound Accept-Encoding = %v, want %v", gotAE, wantAE)
	}
	for i, v := range gotINM {
		if v != "" {
			t.Fatalf("outbound If-None-Match[%d] = %q, want empty", i, v)
		}
	}

	// HEAD must not overwrite upstream Content-Length.
	headResp, err := client.Head(srv.URL() + "/v1internal:fetchAvailableModels")
	if err != nil {
		t.Fatal(err)
	}
	_ = headResp.Body.Close()
	if headResp.ContentLength != 4096 {
		t.Fatalf("HEAD Content-Length = %d, want 4096", headResp.ContentLength)
	}

	// Upstream returns gzip on a no-op response when client rejected gzip -> decode to plain JSON.
	noopReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/v1internal:fetchAvailableModels?mode=gzip_noop", bytes.NewReader([]byte(`{}`)))
	noopReq.Header.Set("Accept-Encoding", "identity")
	noopResp, err := client.Do(noopReq)
	if err != nil {
		t.Fatal(err)
	}
	noopBody, _ := io.ReadAll(noopResp.Body)
	_ = noopResp.Body.Close()
	if noopResp.Header.Get("Content-Encoding") != "" || !bytes.Contains(noopBody, []byte(`"gemini-helium-tiered-high"`)) {
		t.Fatalf("expected decoded plain body for non-gzip client, got ce=%q body=%s", noopResp.Header.Get("Content-Encoding"), noopBody)
	}

	// Non-200, unsupported Content-Encoding, and multi-value Content-Encoding must pass through untouched.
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

	respMulti, err := client.Post(srv.URL()+"/v1internal:fetchAvailableModels?mode=multi_ce", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	multiBody, _ := io.ReadAll(respMulti.Body)
	_ = respMulti.Body.Close()
	if !slices.Equal(respMulti.Header.Values("Content-Encoding"), []string{"gzip", "br"}) || string(multiBody) != "multi-encoded-bytes" {
		t.Fatalf("expected multi_ce passthrough, got ce=%v body=%s", respMulti.Header.Values("Content-Encoding"), multiBody)
	}

	st := srv.Stats()
	if st.TierRewriteRequests != uint64(len(acceptCases)) {
		t.Fatalf("TierRewriteRequests = %d, want %d", st.TierRewriteRequests, len(acceptCases))
	}
	if !slices.Equal(st.TierOverrides.Flash, []string{"gemini-helium-tiered-high"}) {
		t.Fatalf("unexpected snapshot TierOverrides: %+v", st.TierOverrides)
	}
	// Mutating Snapshot slices must not alias Server config.
	st.TierOverrides.Flash[0] = "mutated"
	if got := srv.Stats().TierOverrides.Flash[0]; got != "gemini-helium-tiered-high" {
		t.Fatalf("Stats() aliased Server TierOverrides slice: got %q", got)
	}
}
