package proxy_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dzshzx/agy-proxy/internal/proxy"
)

func TestProcessMediaPayload_Agy163VideoTrimAndBudgetOrder(t *testing.T) {
	// Simulate agy 1.6.3 exact wire format: role="model" on functionResponse,
	// two parallel read_file(VideoOptions) slices of the exact same untrimmed MP4.
	origRaw := bytes.Repeat([]byte("V1D30-FULL-CLIP-"), 20000) // 320,000 B raw (~426 KiB b64)
	origB64 := base64.StdEncoding.EncodeToString(origRaw)

	var hookCalls atomic.Int32
	trimmer := proxy.NewVideoTrimmerForTest(func(_ context.Context, rawVideo []byte, spec proxy.VideoMetadataSpec) ([]byte, error) {
		hookCalls.Add(1)
		if !bytes.Equal(rawVideo, origRaw) {
			return nil, errors.New("unexpected input video bytes")
		}
		tag := "trim-a"
		if spec.Start.Milliseconds() == 3500 {
			tag = "trim-b"
		}
		if spec.StripAudio {
			tag += "-noaudio"
		} else {
			tag += "-withaudio"
		}
		return bytes.Repeat([]byte(tag), 1200), nil // ~15-20 KiB raw (>>10% smaller)
	})

	reqDoc := map[string]any{
		"request": map[string]any{
			"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "inspect sample.mp4"}}},
				map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"functionCall": map[string]any{"id": "call_v1", "name": "read_file"}},
						map[string]any{"functionCall": map[string]any{"id": "call_v2", "name": "read_file"}},
					},
				},
				map[string]any{
					"role": "model", // agy 1.6.3 uses role="model" for functionResponse
					"parts": []any{
						map[string]any{
							"functionResponse": map[string]any{
								"id":       "call_v1",
								"name":     "read_file",
								"response": map[string]any{"output": "Showing 1000-2500 ms."},
								"parts": []any{
									map[string]any{
										"inlineData":      map[string]any{"mimeType": "video/mp4", "data": origB64},
										"mediaResolution": map[string]any{"level": 3},
										"videoMetadata": map[string]any{
											"startOffset":   "1s",
											"endOffset":     "2.500s",
											"fps":           4,
											"contentLayers": []any{1},
										},
										"mediaProcessing": 1,
									},
								},
							},
						},
						map[string]any{
							"functionResponse": map[string]any{
								"id":       "call_v2",
								"name":     "read_file",
								"response": map[string]any{"output": "Showing 3500-4500 ms."},
								"parts": []any{
									map[string]any{
										"inlineData":      map[string]any{"mimeType": "video/mp4", "data": origB64},
										"mediaResolution": map[string]any{"level": 3},
										"videoMetadata": map[string]any{
											"startOffset":   "3.500s",
											"endOffset":     "4.500s",
											"fps":           8,
											"contentLayers": []any{1, 2},
										},
										"mediaProcessing": 1,
									},
								},
							},
						},
					},
				},
			},
		},
	}

	rawReq, _ := json.Marshal(reqDoc)
	// Budget is 100 KiB b64: BOTH untrimmed clips (~426 KiB each) would blow budget,
	// but AFTER trimming (~20 KiB each), BOTH slices fit inside 100 KiB and survive!
	opts := proxy.MediaProcessOptions{
		OffloadMedia:      true,
		OffloadKeepTurns:  1,
		OffloadMinBytes:   4096,
		OffloadTurnBudget: 100 * 1024,
		TrimVideo:         true,
		VideoTrimMinBytes: 64 * 1024,
	}

	res1 := proxy.ProcessMediaPayload(context.Background(), rawReq, opts, trimmer)
	if !res1.Rewritten || res1.TrimmedItems != 2 || res1.OffloadedItems != 0 || res1.SavedTrim <= 500_000 {
		t.Fatalf("unexpected first trim result: %+v", res1)
	}
	if hookCalls.Load() != 2 {
		t.Fatalf("expected 2 trim hook calls, got %d", hookCalls.Load())
	}
	if bytes.Contains(res1.Body, []byte("startOffset")) || bytes.Contains(res1.Body, []byte("endOffset")) {
		t.Fatal("startOffset/endOffset should be removed after trimming video clip to requested range")
	}
	if !bytes.Contains(res1.Body, []byte(`"fps":4`)) || !bytes.Contains(res1.Body, []byte(`"fps":8`)) {
		t.Fatal("fps metadata should be preserved after trimming")
	}

	// Second call on identical payload must hit LRU cache (0 extra hook calls) and produce byte-identical output.
	res2 := proxy.ProcessMediaPayload(context.Background(), rawReq, opts, trimmer)
	if hookCalls.Load() != 2 {
		t.Fatalf("expected LRU cache hit with 0 extra hook calls, got %d total", hookCalls.Load())
	}
	if res2.TrimCacheHits != 2 || !bytes.Equal(res1.Body, res2.Body) {
		t.Fatalf("expected 2 cache hits and deterministic bytes: hits=%d equal=%v", res2.TrimCacheHits, bytes.Equal(res1.Body, res2.Body))
	}

	// Next user turn: completed prior-turn videos MUST be evicted in Phase 1 BEFORE trimming!
	reqMap := reqDoc["request"].(map[string]any)
	contents := reqMap["contents"].([]any)
	contents = append(contents,
		map[string]any{"role": "model", "parts": []any{map[string]any{"text": "seen both slices"}}},
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "now fix the animation"}}},
	)
	reqMap["contents"] = contents
	rawNextTurn, _ := json.Marshal(reqDoc)

	freshTrimmer := proxy.NewVideoTrimmerForTest(func(_ context.Context, _ []byte, _ proxy.VideoMetadataSpec) ([]byte, error) {
		t.Error("trimmer must not be called for completed prior-turn videos evicted in Phase 1")
		return nil, errors.New("should not run")
	})
	resNext := proxy.ProcessMediaPayload(context.Background(), rawNextTurn, opts, freshTrimmer)
	if !resNext.Rewritten || resNext.OffloadedItems != 2 || resNext.TrimmedItems != 0 {
		t.Fatalf("expected prior-turn videos offloaded without trimming: %+v", resNext)
	}
}

func TestOffloadActiveTurnDeduplicatesExactDuplicates(t *testing.T) {
	sameImg := strings.Repeat("IMG1", 5000) // 20,000 B b64
	diffImg := strings.Repeat("IMG2", 5000) // 20,000 B b64

	// Same turn reads sameImg twice with identical metadata plus diffImg once.
	// Older duplicate of sameImg must be deduplicated while newer sameImg and diffImg stay.
	doc := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "audit screenshots"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file"}}}},
			map[string]any{"role": "model", "parts": []any{
				map[string]any{
					"functionResponse": map[string]any{
						"name":     "read_file",
						"response": map[string]any{"output": "read #1"},
						"parts":    []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": sameImg}}},
					},
				},
			}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file"}}}},
			map[string]any{"role": "model", "parts": []any{
				map[string]any{
					"functionResponse": map[string]any{
						"name":     "read_file",
						"response": map[string]any{"output": "read #2"},
						"parts":    []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": diffImg}}},
					},
				},
			}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file"}}}},
			map[string]any{"role": "model", "parts": []any{
				map[string]any{
					"functionResponse": map[string]any{
						"name":     "read_file",
						"response": map[string]any{"output": "read #3 (duplicate of #1)"},
						"parts":    []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": sameImg}}},
					},
				},
			}},
		},
	}

	raw, _ := json.Marshal(doc)
	res := proxy.OffloadHistoricalMedia(raw, 1, 4096, 32<<20)
	if !res.Rewritten || res.RemovedItems != 1 || res.DedupItems != 1 {
		t.Fatalf("expected 1 duplicate removed, got %+v", res)
	}
	if bytes.Count(res.Body, []byte(sameImg)) != 1 {
		t.Fatalf("expected exactly 1 copy of sameImg retained, got %d", bytes.Count(res.Body, []byte(sameImg)))
	}
	if !bytes.Contains(res.Body, []byte(diffImg)) {
		t.Fatal("distinct diffImg should be retained")
	}
	if !bytes.Contains(res.Body, []byte("deduplicated by agy-proxy")) {
		t.Fatal("expected dedup notice in offloaded functionResponse")
	}
}

func TestOffloadDoesNotMergeDifferentVideoWindowsWithoutTrim(t *testing.T) {
	sameMP4 := strings.Repeat("MP4X", 5000) // 20,000 B b64
	doc := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "check two windows"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file"}}}},
			map[string]any{"role": "model", "parts": []any{
				map[string]any{
					"inlineData":    map[string]any{"mimeType": "video/mp4", "data": sameMP4},
					"videoMetadata": map[string]any{"startOffset": "1s", "endOffset": "2s", "fps": 4},
				},
			}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file"}}}},
			map[string]any{"role": "model", "parts": []any{
				map[string]any{
					"inlineData":    map[string]any{"mimeType": "video/mp4", "data": sameMP4},
					"videoMetadata": map[string]any{"startOffset": "5s", "endOffset": "6s", "fps": 4},
				},
			}},
		},
	}
	raw, _ := json.Marshal(doc)
	res := proxy.OffloadHistoricalMedia(raw, 1, 4096, 32<<20)
	if res.Rewritten || res.DedupItems != 0 {
		t.Fatalf("different videoMetadata windows must not be falsely deduplicated: %+v", res)
	}
}

func TestRealFFmpegVideoTrimEndToEnd(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on host; skipping real ffmpeg E2E test")
	}

	// Generate a 6-second real H.264 + AAC test clip (~350-650 KiB).
	tmpDir := t.TempDir()
	mp4Path := filepath.Join(tmpDir, "test.mp4")
	gen := exec.Command(ffmpegPath,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30:duration=6",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=6",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest",
		mp4Path,
	)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate test mp4 failed: %v (%s)", err, string(out))
	}
	rawMP4, err := os.ReadFile(mp4Path)
	if err != nil {
		t.Fatal(err)
	}
	b64MP4 := base64.StdEncoding.EncodeToString(rawMP4)

	var upstreamGot []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			gr, gerr := gzip.NewReader(r.Body)
			if gerr != nil {
				http.Error(w, gerr.Error(), http.StatusBadRequest)
				return
			}
			defer gr.Close()
			reader = gr
		}
		upstreamGot, _ = io.ReadAll(reader)
		_, _ = w.Write([]byte("OK"))
	}))
	defer upstream.Close()

	srv := startTestProxy(t, func(c *proxy.Config) {
		c.OffloadMedia = true
		c.TrimVideo = true
		c.VideoTrimMinBytes = 64 * 1024
		c.FFmpegBin = ffmpegPath
	}, upstream.URL)

	reqDoc := map[string]any{
		"request": map[string]any{
			"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "check 1s..2s"}}},
				map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{
							"functionResponse": map[string]any{
								"name":     "read_file",
								"response": map[string]any{"output": "Showing 1000-2000 ms."},
								"parts": []any{
									map[string]any{
										"inlineData": map[string]any{"mimeType": "video/mp4", "data": b64MP4},
										"videoMetadata": map[string]any{
											"startOffset":   "1s",
											"endOffset":     "2s",
											"fps":           4,
											"contentLayers": []any{1},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	bodyBytes, _ := json.Marshal(reqDoc)

	// Send twice to test real ffmpeg trim + LRU cache hit + determinism.
	var firstGot []byte
	for i := range 2 {
		resp, err := http.Post(srv.URL()+"/v1internal:streamGenerateContent?alt=sse", "application/json", bytes.NewReader(bodyBytes))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("req %d status=%d", i, resp.StatusCode)
		}
		if i == 0 {
			firstGot = append([]byte(nil), upstreamGot...)
		} else if !bytes.Equal(firstGot, upstreamGot) {
			t.Fatal("cached trimmed request was not byte-identical")
		}
	}

	if len(firstGot) >= len(bodyBytes)/2 {
		t.Fatalf("expected >50%% reduction on 1s slice of 6s video, got %d -> %d bytes", len(bodyBytes), len(firstGot))
	}
	if bytes.Contains(firstGot, []byte("startOffset")) || bytes.Contains(firstGot, []byte("endOffset")) {
		t.Fatal("expected startOffset/endOffset removed after trimming")
	}
	st := srv.Stats()
	if st.VideoTrimRequests != 2 || st.VideoTrimItems != 2 || st.VideoTrimCacheHits != 1 || st.SavedVideoTrimBytes == 0 {
		t.Fatalf("unexpected video trim stats: %+v", st)
	}
}

func TestVideoTrimmerFallbacksAndSkipCache(t *testing.T) {
	origRaw := bytes.Repeat([]byte("ABCDEFGH"), 40000) // 320,000 B raw
	origB64 := base64.StdEncoding.EncodeToString(origRaw)
	spec := proxy.VideoMetadataSpec{HasStart: true, Start: 1_000_000_000, HasEnd: true, End: 2_000_000_000, FPS: 4}

	// 1. Missing ffmpeg binary falls back gracefully without error.
	missing := proxy.NewVideoTrimmer("nonexistent-ffmpeg-binary-xyz")
	if _, _, ok := missing.TrimBase64(context.Background(), origB64, spec); ok {
		t.Fatal("expected missing ffmpeg to fall back")
	}

	// 2. Non-shrinking output falls back and caches the skip decision (hook called once, not twice).
	var calls atomic.Int32
	noGain := proxy.NewVideoTrimmerForTest(func(_ context.Context, raw []byte, _ proxy.VideoMetadataSpec) ([]byte, error) {
		calls.Add(1)
		return raw, nil // 0% savings
	})
	if _, hit, ok := noGain.TrimBase64(context.Background(), origB64, spec); ok || hit {
		t.Fatalf("expected first non-shrinking trim to skip (hit=%v ok=%v)", hit, ok)
	}
	if _, hit, ok := noGain.TrimBase64(context.Background(), origB64, spec); ok || !hit {
		t.Fatalf("expected second call to hit skip cache (hit=%v ok=%v)", hit, ok)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 hook call thanks to skip cache, got %d", calls.Load())
	}

	// 3. Invalid range (end <= start) is rejected immediately without invoking hook.
	badRange := proxy.VideoMetadataSpec{HasStart: true, Start: 5_000_000_000, HasEnd: true, End: 3_000_000_000}
	if _, _, ok := noGain.TrimBase64(context.Background(), origB64, badRange); ok {
		t.Fatal("invalid range end <= start must not trim")
	}
	if calls.Load() != 1 {
		t.Fatalf("invalid range should not invoke hook, got %d calls", calls.Load())
	}
}
