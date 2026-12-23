package proxy_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dzshzx/agy-proxy/internal/proxy"
)

func TestOffloadHistoricalMedia_TurnBoundariesAndDeterminism(t *testing.T) {
	bigImgA := strings.Repeat("AAAA", 2500) // 10,000 B base64
	bigVidB := strings.Repeat("BBBB", 4000) // 16,000 B base64
	bigImgC := strings.Repeat("CCCC", 2500) // 10,000 B base64

	// Scenario 1: Single multi-step user turn comparing two images (ImgA in step 1, VidB in step 2).
	// Both belong to the SAME active user turn (keepTurns=1), so NEITHER should be evicted while the turn is still in flight!
	sameTurnReq := map[string]any{
		"project": "p1",
		"model":   "models/gemini-4-carbon",
		"request": map[string]any{
			"contents": []any{
				map[string]any{
					"role":  "user",
					"parts": []any{map[string]any{"text": "Compare image A and video B"}},
				},
				map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"thought": true, "text": "reading A", "thoughtSignature": "sig-1"},
						map[string]any{"functionCall": map[string]any{"name": "read_file", "args": map[string]any{"Path": "a.png"}}},
					},
				},
				map[string]any{
					"role": "user",
					"parts": []any{
						map[string]any{
							"functionResponse": map[string]any{
								"name":     "read_file",
								"response": map[string]any{"output": "ok"},
								"parts": []any{
									map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": bigImgA}},
								},
							},
						},
					},
				},
				map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"thought": true, "text": "reading B", "thoughtSignature": "sig-2"},
						map[string]any{"functionCall": map[string]any{"name": "read_file", "args": map[string]any{"Path": "b.mp4"}}},
					},
				},
				map[string]any{
					"role": "user",
					"parts": []any{
						map[string]any{
							"functionResponse": map[string]any{
								"name":     "read_file",
								"response": map[string]any{"output": "ok"},
								"parts": []any{
									map[string]any{"inlineData": map[string]any{"mimeType": "video/mp4", "data": bigVidB}},
								},
							},
						},
					},
				},
			},
		},
	}

	rawSameTurn, _ := json.Marshal(sameTurnReq)
	resSame := proxy.OffloadHistoricalMedia(rawSameTurn, 1, 4096, 32<<20)
	if resSame.Rewritten || resSame.RemovedItems != 0 {
		t.Fatalf("expected active multi-step turn media to stay intact, got rewritten=%v removed=%d", resSame.Rewritten, resSame.RemovedItems)
	}

	// Scenario 2: User starts Turn 2 (with a direct user attachment ImgC + text prompt).
	// Turn 1's ImgA and VidB are now historical and MUST be deterministically offloaded,
	// while Turn 2's fresh ImgC stays intact!
	reqObj := sameTurnReq["request"].(map[string]any)
	contents := reqObj["contents"].([]any)
	contents = append(contents,
		map[string]any{
			"role":  "model",
			"parts": []any{map[string]any{"text": "A is a chart and B is a clip.", "thoughtSignature": "sig-3"}},
		},
		map[string]any{
			"role": "user",
			"parts": []any{
				map[string]any{"text": "Now check C as well"},
				map[string]any{
					"inlineData":      map[string]any{"mimeType": "image/jpeg", "data": bigImgC},
					"mediaResolution": map[string]any{"level": "MEDIA_RESOLUTION_HIGH"},
				},
			},
		},
	)
	reqObj["contents"] = contents
	rawTurn2, _ := json.Marshal(sameTurnReq)

	resTurn2 := proxy.OffloadHistoricalMedia(rawTurn2, 1, 4096, 32<<20)
	if !resTurn2.Rewritten || resTurn2.RemovedItems != 2 {
		t.Fatalf("expected 2 historical items offloaded in Turn 2, got rewritten=%v removed=%d", resTurn2.Rewritten, resTurn2.RemovedItems)
	}
	if bytes.Contains(resTurn2.Body, []byte(bigImgA)) || bytes.Contains(resTurn2.Body, []byte(bigVidB)) {
		t.Fatal("historical media A or B still present after offload")
	}
	if !bytes.Contains(resTurn2.Body, []byte(bigImgC)) {
		t.Fatal("active turn media C was mistakenly offloaded")
	}
	if !bytes.Contains(resTurn2.Body, []byte(`"sig-1"`)) || !bytes.Contains(resTurn2.Body, []byte(`"sig-3"`)) {
		t.Fatal("thoughtSignature fields were lost during offload")
	}

	// Determinism check: running offload again on rawTurn2 must produce byte-for-byte identical output
	// so server-side prefix KV cache stays stable across turns.
	resTurn2Repeat := proxy.OffloadHistoricalMedia(rawTurn2, 1, 4096, 32<<20)
	if !bytes.Equal(resTurn2.Body, resTurn2Repeat.Body) {
		t.Fatal("offload output is not deterministic across invocations")
	}

	// Scenario 3: User starts Turn 3 (text-only). Turn 2's direct attachment ImgC (plus its companion mediaResolution)
	// must now also be offloaded while preserving the user's "Now check C as well" prompt text!
	contents = append(contents,
		map[string]any{
			"role":  "model",
			"parts": []any{map[string]any{"text": "C looks good."}},
		},
		map[string]any{
			"role":  "user",
			"parts": []any{map[string]any{"text": "Summarize all three."}},
		},
	)
	reqObj["contents"] = contents
	rawTurn3, _ := json.Marshal(sameTurnReq)
	resTurn3 := proxy.OffloadHistoricalMedia(rawTurn3, 1, 4096, 32<<20)
	if !resTurn3.Rewritten || resTurn3.RemovedItems != 3 {
		t.Fatalf("expected all 3 historical items offloaded in Turn 3, got %d", resTurn3.RemovedItems)
	}
	if bytes.Contains(resTurn3.Body, []byte(bigImgC)) || bytes.Contains(resTurn3.Body, []byte("mediaResolution")) {
		t.Fatal("ImgC or companion mediaResolution was not stripped in Turn 3")
	}
	if !bytes.Contains(resTurn3.Body, []byte("Now check C as well")) {
		t.Fatal("user prompt text accompanying direct inlineData attachment was lost")
	}
}

func TestOffloadActiveTurnBudgetEvictsOldestFirst(t *testing.T) {
	clip1 := strings.Repeat("1111", 3000) // 12,000 B
	clip2 := strings.Repeat("2222", 3000) // 12,000 B
	clip3 := strings.Repeat("3333", 3000) // 12,000 B

	// Single active turn reading 3 clips with a 25,000 B active-turn budget:
	// newest two (clip3 + clip2 = 24,000 B <= 25,000 B) stay, oldest (clip1) is evicted!
	doc := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "inspect 3 clips"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file"}}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"inline_data": map[string]any{"mime_type": "video/mp4", "data": clip1}}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file"}}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"inline_data": map[string]any{"mime_type": "video/mp4", "data": clip2}}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file"}}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"inline_data": map[string]any{"mime_type": "video/mp4", "data": clip3}}}},
		},
	}
	raw, _ := json.Marshal(doc)
	res := proxy.OffloadHistoricalMedia(raw, 1, 1024, 25000)
	if !res.Rewritten || res.RemovedItems != 1 {
		t.Fatalf("expected 1 oldest item evicted by turn budget, got rewritten=%v removed=%d", res.Rewritten, res.RemovedItems)
	}
	if bytes.Contains(res.Body, []byte(clip1)) {
		t.Fatal("oldest clip1 should have been evicted")
	}
	if !bytes.Contains(res.Body, []byte(clip2)) || !bytes.Contains(res.Body, []byte(clip3)) {
		t.Fatal("newest clip2 and clip3 should have been retained")
	}
}

func TestServerEndToEndOffloadPlusGzip(t *testing.T) {
	oldBlob := strings.Repeat("Z9aB", 5000) // 20,000 B
	var upstreamReceived []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gr, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		upstreamReceived, _ = io.ReadAll(gr)
		_ = gr.Close()
		_, _ = w.Write([]byte("OK"))
	}))
	defer upstream.Close()

	srv := startTestProxy(t, func(c *proxy.Config) {
		c.OffloadMedia = true
		c.OffloadKeepTurns = 1
		c.OffloadMinBytes = 1024
	}, upstream.URL)

	reqDoc := map[string]any{
		"request": map[string]any{
			"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "video/mp4", "data": oldBlob}}}},
				map[string]any{"role": "model", "parts": []any{map[string]any{"text": "seen video"}}},
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "next question: " + strings.Repeat("padding ", 300)}}},
			},
		},
	}
	rawBody, _ := json.Marshal(reqDoc)
	resp, err := http.Post(srv.URL()+"/v1internal:streamGenerateContent?alt=sse", "application/json", bytes.NewReader(rawBody))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if bytes.Contains(upstreamReceived, []byte(oldBlob)) {
		t.Fatal("upstream still received historical video blob")
	}
	st := srv.Stats()
	if st.MediaOffloadItems != 1 || st.SavedOffloadBytes < 18000 || st.RequestsCompressed != 1 {
		t.Fatalf("unexpected offload+gzip stats: %+v", st)
	}
}

func TestOffloadMaxBodyChunkedStitchAndMalformedPassthrough(t *testing.T) {
	var upstreamGot []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer gr.Close()
			reader = gr
		}
		upstreamGot, _ = io.ReadAll(reader)
		_, _ = w.Write([]byte("OK"))
	}))
	defer upstream.Close()

	// Set tiny OffloadMaxBody (4 KiB) and verify a 40 KiB chunked request stitches seamlessly without data loss.
	srv := startTestProxy(t, func(c *proxy.Config) {
		c.OffloadMedia = true
		c.OffloadMaxBody = 4096
	}, upstream.URL)

	oversized := []byte(`{"request":{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + strings.Repeat("ABCD", 10000) + `"}}]}]}}`)
	req, _ := http.NewRequest(http.MethodPost, srv.URL()+"/v1internal:streamGenerateContent", struct{ io.Reader }{bytes.NewReader(oversized)})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !bytes.Equal(upstreamGot, oversized) {
		t.Fatalf("oversized chunked stitch mismatch: got %d B, want %d B", len(upstreamGot), len(oversized))
	}

	// Malformed JSON containing "inlineData" needle passes through untouched.
	malformed := []byte(`{"inlineData": broken-json` + strings.Repeat("!", 1500))
	res := proxy.OffloadHistoricalMedia(malformed, 1, 10, 0)
	if res.Rewritten || !bytes.Equal(res.Body, malformed) {
		t.Fatal("malformed JSON should fall back to original bytes")
	}
}

func TestOffloadPreservesFreshMediaBeforeInjectedSystemMessage(t *testing.T) {
	oldImg := strings.Repeat("OLD0", 3000)   // 12,000 B
	freshImg := strings.Repeat("NEW1", 3000) // 12,000 B
	freshVid := strings.Repeat("VID2", 4000) // 16,000 B

	// Case 1: Consecutive role="user" (Turn 2 user prompt with fresh image followed immediately
	// by a hook-injected role="user" <SYSTEM_MESSAGE>). Turn 1's oldImg must be offloaded,
	// while Turn 2's freshImg MUST remain intact for the model to see!
	consecutiveUserDoc := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": oldImg}}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "Turn 1 completed."}}},
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "Inspect this new screenshot"},
				map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": freshImg}},
			}},
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "The following is a <SYSTEM_MESSAGE> not actually sent by the user."},
			}},
		},
	}
	raw1, _ := json.Marshal(consecutiveUserDoc)
	res1 := proxy.OffloadHistoricalMedia(raw1, 1, 4096, 32<<20)
	if !res1.Rewritten || res1.RemovedItems != 1 {
		t.Fatalf("case 1 expected only Turn 1 oldImg offloaded, got %+v", res1)
	}
	if bytes.Contains(res1.Body, []byte(oldImg)) {
		t.Fatal("case 1: Turn 1 oldImg should have been offloaded")
	}
	if !bytes.Contains(res1.Body, []byte(freshImg)) {
		t.Fatal("case 1: Turn 2 freshImg was mistakenly evicted by trailing <SYSTEM_MESSAGE>")
	}

	// Case 2: agy 1.6.x role="model" functionResponse carrying read_file video followed immediately
	// by a hook-injected role="user" <SYSTEM_MESSAGE>. The unread video MUST NOT be evicted!
	modelFRPlusSysDoc := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "read clip.mp4"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file"}}}},
			map[string]any{"role": "model", "parts": []any{
				map[string]any{
					"functionResponse": map[string]any{
						"name":     "read_file",
						"response": map[string]any{"output": "Showing 0-1000 ms."},
						"parts":    []any{map[string]any{"inlineData": map[string]any{"mimeType": "video/mp4", "data": freshVid}}},
					},
				},
			}},
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "The following is a <SYSTEM_MESSAGE> not actually sent by the user."},
			}},
		},
	}
	raw2, _ := json.Marshal(modelFRPlusSysDoc)
	res2 := proxy.OffloadHistoricalMedia(raw2, 1, 4096, 32<<20)
	if res2.Rewritten || res2.RemovedItems != 0 {
		t.Fatalf("case 2 expected unread model functionResponse media preserved, got %+v", res2)
	}
	if !bytes.Contains(res2.Body, []byte(freshVid)) {
		t.Fatal("case 2: freshVid in role=model functionResponse was mistakenly evicted")
	}

	// Case 3: A <SYSTEM_MESSAGE> arriving AFTER a completed model reply starts a new turn
	// (e.g. subagent notification or scheduled wakeup), so prior turn media IS offloaded.
	afterReplySysDoc := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": oldImg}}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "Finished inspecting functionResponse code."}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "<SYSTEM_MESSAGE> subagent completed"}}},
		},
	}
	raw3, _ := json.Marshal(afterReplySysDoc)
	res3 := proxy.OffloadHistoricalMedia(raw3, 1, 4096, 32<<20)
	if !res3.Rewritten || res3.RemovedItems != 1 || bytes.Contains(res3.Body, []byte(oldImg)) {
		t.Fatalf("case 3 expected oldImg offloaded once model replied before next <SYSTEM_MESSAGE>, got %+v", res3)
	}
}
