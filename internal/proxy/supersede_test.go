package proxy_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dzshzx/agy-proxy/internal/proxy"
)

func makeTextBody(prefix string, totalBytes int) string {
	if len(prefix) >= totalBytes {
		return prefix
	}
	var b strings.Builder
	b.Grow(totalBytes)
	b.WriteString(prefix)
	for b.Len() < totalBytes {
		rem := totalBytes - b.Len()
		chunk := "0123456789abcdef"
		if rem < len(chunk) {
			b.WriteString(chunk[:rem])
		} else {
			b.WriteString(chunk)
		}
	}
	return b.String()
}

func readFileWithHeader(a, b, n, size int) string {
	return makeTextBody(fmt.Sprintf("Showing lines %d-%d of %d\n", a, b, n), size)
}

func testOpts() proxy.ToolDedupOptions {
	return proxy.ToolDedupOptions{
		KeepTurns:     1,
		MinBytes:      proxy.DefaultDedupToolMinBytes,
		MinSavedBytes: proxy.DefaultDedupToolMinSavedBytes,
	}
}

func callPart(key, id, name string, args map[string]any) map[string]any {
	fc := map[string]any{"name": name, "args": args}
	if id != "" {
		fc["id"] = id
	}
	return map[string]any{key: fc}
}

func respPart(key, id, name string, response map[string]any) map[string]any {
	fr := map[string]any{"name": name, "response": response}
	if id != "" {
		fr["id"] = id
	}
	return map[string]any{key: fr}
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	return b
}

func extractContents(t *testing.T, raw []byte, wrapped bool) []map[string]any {
	t.Helper()
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal result failed: %v", err)
	}
	holder := top
	if wrapped {
		holder = top["request"].(map[string]any)
	}
	items := holder["contents"].([]any)
	out := make([]map[string]any, len(items))
	for i, it := range items {
		out[i] = it.(map[string]any)
	}
	return out
}

func partTextField(t *testing.T, content map[string]any, partIdx int, frKey, respKey string) string {
	t.Helper()
	parts := content["parts"].([]any)
	part := parts[partIdx].(map[string]any)
	fr := part[frKey].(map[string]any)
	resp := fr["response"].(map[string]any)
	return resp[respKey].(string)
}

func TestDedupSupersededTools_FastPathAndDefaults(t *testing.T) {
	raw := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
	res := proxy.DedupSupersededTools(raw, testOpts())
	if res.Rewritten || res.SupersededItems != 0 || res.SavedBytes != 0 {
		t.Fatalf("unexpected rewrite on fast path: %+v", res)
	}
	if &res.Body[0] != &raw[0] {
		t.Fatal("expected fast path to return original slice without copying")
	}

	if cfg := proxy.DefaultConfig(); cfg.DedupTools {
		t.Fatal("expected DedupTools default to be false")
	}
}

func TestDedupSupersededTools_LineRangeRules(t *testing.T) {
	cases := []struct {
		name       string
		histArgs   map[string]any
		histText   string
		laterArgs  map[string]any
		laterText  string
		wantDedup  bool
		wantSubstr string
	}{
		{
			name:       "covered header range supersedes",
			histArgs:   map[string]any{"Path": "/repo/a.go"},
			histText:   readFileWithHeader(10, 80, 200, 16000),
			laterArgs:  map[string]any{"Path": "/repo/a.go"},
			laterText:  readFileWithHeader(1, 120, 200, 10000),
			wantDedup:  true,
			wantSubstr: "[Superseded read_file (/repo/a.go, lines 10-80, 16000 bytes) - newer read/edit in later turn; re-read if needed]",
		},
		{
			name:      "non-overlapping range does not supersede",
			histArgs:  map[string]any{"Path": "/repo/a.go"},
			histText:  readFileWithHeader(1, 50, 200, 10000),
			laterArgs: map[string]any{"Path": "/repo/a.go"},
			laterText: readFileWithHeader(51, 120, 200, 10000),
			wantDedup: false,
		},
		{
			name:      "partial overlap does not supersede",
			histArgs:  map[string]any{"Path": "/repo/a.go"},
			histText:  readFileWithHeader(10, 80, 200, 10000),
			laterArgs: map[string]any{"Path": "/repo/a.go"},
			laterText: readFileWithHeader(40, 120, 200, 10000),
			wantDedup: false,
		},
		{
			name:      "missing header and missing args range does not guess full file",
			histArgs:  map[string]any{"Path": "/repo/a.go"},
			histText:  makeTextBody("plain content without header\n", 10000),
			laterArgs: map[string]any{"Path": "/repo/a.go"},
			laterText: readFileWithHeader(1, 500, 500, 10000),
			wantDedup: false,
		},
		{
			name:       "explicit StartLine EndLine fallback without header",
			histArgs:   map[string]any{"Path": "/repo/a.go", "StartLine": 5, "EndLine": 40, "ByteOffset": 0},
			histText:   makeTextBody("content without header\n", 16000),
			laterArgs:  map[string]any{"Path": "/repo/a.go"},
			laterText:  readFileWithHeader(1, 50, 100, 10000),
			wantDedup:  true,
			wantSubstr: "[Superseded read_file (/repo/a.go, lines 5-40, 16000 bytes) - newer read/edit in later turn; re-read if needed]",
		},
		{
			name:      "nonzero ByteOffset cannot be superseded by reread",
			histArgs:  map[string]any{"Path": "/repo/a.go", "StartLine": 1, "EndLine": 50, "ByteOffset": 100},
			histText:  readFileWithHeader(1, 50, 100, 10000),
			laterArgs: map[string]any{"Path": "/repo/a.go"},
			laterText: readFileWithHeader(1, 100, 100, 10000),
			wantDedup: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"contents": []any{
					map[string]any{"role": "user", "parts": []any{map[string]any{"text": "read 1"}}},
					map[string]any{"role": "model", "parts": []any{callPart("functionCall", "c1", "read_file", tc.histArgs)}},
					map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "c1", "read_file", map[string]any{"output": tc.histText})}},
					map[string]any{"role": "model", "parts": []any{map[string]any{"text": "ok"}}},
					map[string]any{"role": "user", "parts": []any{map[string]any{"text": "read 2"}}},
					map[string]any{"role": "model", "parts": []any{callPart("functionCall", "c2", "read_file", tc.laterArgs)}},
					map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "c2", "read_file", map[string]any{"output": tc.laterText})}},
				},
			}
			raw := mustMarshalJSON(t, payload)
			res := proxy.DedupSupersededTools(raw, testOpts())
			if res.Rewritten != tc.wantDedup {
				t.Fatalf("Rewritten=%v, want %v (items=%d saved=%d)", res.Rewritten, tc.wantDedup, res.SupersededItems, res.SavedBytes)
			}
			if tc.wantDedup {
				contents := extractContents(t, res.Body, false)
				got := partTextField(t, contents[2], 0, "functionResponse", "output")
				if got != tc.wantSubstr {
					t.Fatalf("placeholder mismatch:\ngot:  %q\nwant: %q", got, tc.wantSubstr)
				}
				if len(contents) != 7 {
					t.Fatalf("content count changed: %d", len(contents))
				}
			}
		})
	}
}

func TestDedupSupersededTools_WriteToolsAndNormalization(t *testing.T) {
	cases := []struct {
		name       string
		histPath   string
		histText   string
		histArgs   map[string]any
		writeTool  string
		writeArgs  map[string]any
		writeResp  map[string]any
		wantDedup  bool
		wantSubstr string
	}{
		{
			name:       "edit_file with normalized relative path",
			histPath:   "./a/../b.go",
			histText:   makeTextBody("no header\n", 10000),
			writeTool:  "edit_file",
			writeArgs:  map[string]any{"Path": "b.go", "Target": "x", "Replacement": "y"},
			writeResp:  map[string]any{"output": "ok"},
			wantDedup:  true,
			wantSubstr: "[Superseded read_file (b.go, 10000 bytes) - newer edit in later turn; re-read if needed]",
		},
		{
			name:       "write_file supersedes windows drive path case-insensitively",
			histPath:   `C:\Repo\src\..\pkg\file.go`,
			histText:   readFileWithHeader(1, 100, 100, 10000),
			writeTool:  "write_file",
			writeArgs:  map[string]any{"Path": "c:/Repo/pkg/file.go", "Content": "new"},
			writeResp:  map[string]any{"ok": true},
			wantDedup:  true,
			wantSubstr: "[Superseded read_file (c:/Repo/pkg/file.go, lines 1-100, 10000 bytes) - newer read/edit in later turn; re-read if needed]",
		},
		{
			name:       "write_to_file with TargetFile supersedes",
			histPath:   "/repo/pkg/t.go",
			histText:   makeTextBody("plain\n", 10000),
			writeTool:  "write_to_file",
			writeArgs:  map[string]any{"TargetFile": "/repo/pkg/t.go"},
			writeResp:  map[string]any{"status": "ok"},
			wantDedup:  true,
			wantSubstr: "[Superseded read_file (/repo/pkg/t.go, 10000 bytes) - newer edit in later turn; re-read if needed]",
		},
		{
			name:       "mcp_agy-fast_apply_edits resolves relative edits against cwd",
			histPath:   "/repo/sub/item.go",
			histText:   makeTextBody("plain\n", 10000),
			writeTool:  "mcp_agy-fast_apply_edits",
			writeArgs:  map[string]any{"cwd": "/repo", "edits": []any{map[string]any{"path": "sub/item.go", "hunks": []any{}}}},
			writeResp:  map[string]any{"result": "applied"},
			wantDedup:  true,
			wantSubstr: "[Superseded read_file (/repo/sub/item.go, 10000 bytes) - newer edit in later turn; re-read if needed]",
		},
		{
			name:      "mcp_agy-fast_apply_edits dryRun true does not supersede",
			histPath:  "/repo/sub/item.go",
			histText:  makeTextBody("plain\n", 10000),
			writeTool: "mcp_agy-fast_apply_edits",
			writeArgs: map[string]any{"cwd": "/repo", "dryRun": true, "edits": []any{map[string]any{"path": "sub/item.go"}}},
			writeResp: map[string]any{"result": "validated"},
			wantDedup: false,
		},
		{
			name:      "failed write tool does not supersede",
			histPath:  "/repo/fail.go",
			histText:  makeTextBody("plain\n", 10000),
			writeTool: "edit_file",
			writeArgs: map[string]any{"Path": "/repo/fail.go"},
			writeResp: map[string]any{"error": "permission denied"},
			wantDedup: false,
		},
		{
			name:       "nonzero ByteOffset read_file still superseded by write tool",
			histPath:   "/repo/off.go",
			histText:   readFileWithHeader(1, 50, 100, 10000),
			histArgs:   map[string]any{"Path": "/repo/off.go", "ByteOffset": 512},
			writeTool:  "replace_file_content",
			writeArgs:  map[string]any{"TargetFile": "/repo/off.go"},
			writeResp:  map[string]any{"output": "ok"},
			wantDedup:  true,
			wantSubstr: "[Superseded read_file (/repo/off.go, 10000 bytes) - newer edit in later turn; re-read if needed]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			histArgs := tc.histArgs
			if histArgs == nil {
				histArgs = map[string]any{"Path": tc.histPath}
			}
			payload := map[string]any{
				"contents": []any{
					map[string]any{"role": "user", "parts": []any{map[string]any{"text": "read"}}},
					map[string]any{"role": "model", "parts": []any{callPart("functionCall", "", "read_file", histArgs)}},
					map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "", "read_file", map[string]any{"output": tc.histText})}},
					map[string]any{"role": "model", "parts": []any{map[string]any{"text": "noted"}}},
					map[string]any{"role": "user", "parts": []any{map[string]any{"text": "edit"}}},
					map[string]any{"role": "model", "parts": []any{callPart("functionCall", "", tc.writeTool, tc.writeArgs)}},
					map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "", tc.writeTool, tc.writeResp)}},
				},
			}
			res := proxy.DedupSupersededTools(mustMarshalJSON(t, payload), testOpts())
			if res.Rewritten != tc.wantDedup {
				t.Fatalf("Rewritten=%v, want %v", res.Rewritten, tc.wantDedup)
			}
			if tc.wantDedup {
				got := partTextField(t, extractContents(t, res.Body, false)[2], 0, "functionResponse", "output")
				if got != tc.wantSubstr {
					t.Fatalf("got %q, want %q", got, tc.wantSubstr)
				}
			}
		})
	}
}

func TestDedupSupersededTools_ActiveTurnAndRunCommandUntouched(t *testing.T) {
	sameTurn := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "go"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "1", "read_file", map[string]any{"Path": "/repo/a.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "1", "read_file", map[string]any{"output": readFileWithHeader(1, 100, 100, 10000)})}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "2", "edit_file", map[string]any{"Path": "/repo/a.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "2", "edit_file", map[string]any{"output": "ok"})}},
		},
	}
	if res := proxy.DedupSupersededTools(mustMarshalJSON(t, sameTurn), testOpts()); res.Rewritten {
		t.Fatal("expected active-turn read_file never to be superseded")
	}

	bigCmdOut := makeTextBody("FAIL pkg/foo\n", 16000)
	cmdPayload := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "run 1"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "1", "run_command", map[string]any{"CommandLine": "go test ./... | grep FAIL"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "1", "run_command", map[string]any{"output": bigCmdOut})}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "saw fail"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "run 2"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "2", "run_command", map[string]any{"CommandLine": "go test ./... | grep FAIL"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "2", "run_command", map[string]any{"output": bigCmdOut})}},
		},
	}
	if res := proxy.DedupSupersededTools(mustMarshalJSON(t, cmdPayload), testOpts()); res.Rewritten {
		t.Fatal("expected run_command pipeline never to be touched")
	}
}

func TestDedupSupersededTools_BreakevenGateAndSuffixSelection(t *testing.T) {
	belowMin := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t0"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "1", "read_file", map[string]any{"Path": "/repo/s.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "1", "read_file", map[string]any{"output": readFileWithHeader(1, 50, 50, 7000)})}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "ok"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t1"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "2", "edit_file", map[string]any{"Path": "/repo/s.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "2", "edit_file", map[string]any{"output": "ok"})}},
		},
	}
	if res := proxy.DedupSupersededTools(mustMarshalJSON(t, belowMin), testOpts()); res.Rewritten {
		t.Fatalf("expected <8192 saved bytes to be skipped, got %+v", res)
	}

	hugeTail := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t0"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "1", "read_file", map[string]any{"Path": "/repo/h.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "1", "read_file", map[string]any{"output": readFileWithHeader(1, 100, 100, 10000)})}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": makeTextBody("huge middle ", 30000)}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t1"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "2", "edit_file", map[string]any{"Path": "/repo/h.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "2", "edit_file", map[string]any{"output": "ok"})}},
		},
	}
	if res := proxy.DedupSupersededTools(mustMarshalJSON(t, hugeTail), testOpts()); res.Rewritten {
		t.Fatalf("expected huge-tail candidate failing breakeven to be skipped, got saved=%d", res.SavedBytes)
	}

	suffixCase := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t0"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "1", "read_file", map[string]any{"Path": "/repo/early.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "1", "read_file", map[string]any{"output": readFileWithHeader(1, 40, 40, 5000)})}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": makeTextBody("tail filler ", 40000)}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t1"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "2", "read_file", map[string]any{"Path": "/repo/late.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "2", "read_file", map[string]any{"output": readFileWithHeader(1, 100, 100, 12000)})}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "ok"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t2"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "3", "edit_file", map[string]any{"Path": "/repo/early.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "3", "edit_file", map[string]any{"output": "ok"})}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "4", "edit_file", map[string]any{"Path": "/repo/late.go"})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "4", "edit_file", map[string]any{"output": "ok"})}},
		},
	}
	res := proxy.DedupSupersededTools(mustMarshalJSON(t, suffixCase), testOpts())
	if !res.Rewritten || res.SupersededItems != 1 {
		t.Fatalf("expected only later suffix (1 item) to be superseded, got %+v", res)
	}
	contents := extractContents(t, res.Body, false)
	if got := partTextField(t, contents[2], 0, "functionResponse", "output"); strings.HasPrefix(got, "[Superseded") {
		t.Fatalf("expected early candidate to remain untouched, got %q", got[:40])
	}
	if got := partTextField(t, contents[6], 0, "functionResponse", "output"); !strings.HasPrefix(got, "[Superseded read_file (/repo/late.go, lines 1-100, 12000 bytes)") {
		t.Fatalf("expected late candidate to be superseded, got %q", got)
	}
}

func TestDedupSupersededTools_TruncatedReadDoesNotOverclaimAndMultiTurnPrefixStability(t *testing.T) {
	truncPayload := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t0"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "1", "read_file", map[string]any{"Path": "/repo/big.go", "StartLine": 1, "EndLine": 200})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "1", "read_file", map[string]any{"output": readFileWithHeader(1, 200, 1000, 16000)})}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "ok"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t1"}}},
			map[string]any{"role": "model", "parts": []any{callPart("functionCall", "2", "read_file", map[string]any{"Path": "/repo/big.go", "StartLine": 1, "EndLine": 500})}},
			map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "2", "read_file", map[string]any{"output": makeTextBody("Partial read (lines 1-500 of 1000). Showing bytes 0-46080\n", 10000)})}},
		},
	}
	if res := proxy.DedupSupersededTools(mustMarshalJSON(t, truncPayload), testOpts()); res.Rewritten {
		t.Fatal("byte-truncated Partial read response must NOT fall back to StartLine..EndLine and supersede earlier complete read")
	}

	baseTurns := []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t0"}}},
		map[string]any{"role": "model", "parts": []any{callPart("functionCall", "1", "read_file", map[string]any{"Path": "/repo/stable.go"})}},
		map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "1", "read_file", map[string]any{"output": readFileWithHeader(1, 100, 100, 16000)})}},
		map[string]any{"role": "model", "parts": []any{map[string]any{"text": "ok"}}},
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "t1"}}},
		map[string]any{"role": "model", "parts": []any{callPart("functionCall", "2", "edit_file", map[string]any{"Path": "/repo/stable.go"})}},
		map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "2", "edit_file", map[string]any{"output": "ok"})}},
	}
	res1 := proxy.DedupSupersededTools(mustMarshalJSON(t, map[string]any{"contents": baseTurns}), testOpts())
	if !res1.Rewritten || res1.SupersededItems != 1 {
		t.Fatalf("expected turn 1 rewrite, got %+v", res1)
	}
	prefixTurn1 := extractContents(t, res1.Body, false)[:7]

	growing := append([]any{}, baseTurns...)
	for round := 2; round <= 4; round++ {
		growing = append(growing,
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": makeTextBody("later conversation filler ", 30000)}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": fmt.Sprintf("turn %d", round)}}},
		)
		resN := proxy.DedupSupersededTools(mustMarshalJSON(t, map[string]any{"contents": growing}), testOpts())
		if !resN.Rewritten || resN.SupersededItems != 1 {
			t.Fatalf("turn %d flipped rewrite decision (double cache bust): %+v", round, resN)
		}
		prefixTurnN := extractContents(t, resN.Body, false)[:7]
		if !bytes.Equal(mustMarshalJSON(t, prefixTurn1), mustMarshalJSON(t, prefixTurnN)) {
			t.Fatalf("turn %d prefix diverged from turn 1", round)
		}
	}
}

func TestDedupSupersededTools_StructuralPreservationAndEnvelopes(t *testing.T) {
	payload := map[string]any{
		"model": "gemini-test",
		"request": map[string]any{
			"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "inspect"}}},
				map[string]any{
					"role": "model",
					"parts": []any{
						callPart("function_call", "id-camel", "read_file", map[string]any{"Path": "/repo/x.go"}),
					},
				},
				map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{
							"thoughtSignature":  "sig-camel-123",
							"thought_signature": "sig-snake-456",
							"extraPartKey":      "keep-me",
							"function_response": map[string]any{
								"id":   "id-camel",
								"name": "read_file",
								"response": map[string]any{
									"result":    readFileWithHeader(1, 200, 200, 10000),
									"extraResp": true,
								},
							},
						},
						map[string]any{"text": "sibling-part"},
					},
				},
				map[string]any{
					"role": "model",
					"parts": []any{
						callPart("functionCall", "id-media", "read_file", map[string]any{"Path": "/repo/img.png"}),
					},
				},
				map[string]any{
					"role": "user",
					"parts": []any{
						map[string]any{
							"functionResponse": map[string]any{
								"id":   "id-media",
								"name": "read_file",
								"response": map[string]any{
									"output": makeTextBody("caption ", 9000),
								},
								"parts": []any{
									map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "QUJDRA=="}},
								},
							},
						},
					},
				},
				map[string]any{"role": "model", "parts": []any{map[string]any{"text": "done"}}},
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "update"}}},
				map[string]any{"role": "model", "parts": []any{
					callPart("function_call", "e1", "edit_file", map[string]any{"Path": "/repo/x.go"}),
					callPart("functionCall", "e2", "edit_file", map[string]any{"Path": "/repo/img.png"}),
				}},
				map[string]any{"role": "user", "parts": []any{
					respPart("function_response", "e1", "edit_file", map[string]any{"output": "ok"}),
					respPart("functionResponse", "e2", "edit_file", map[string]any{"output": "ok"}),
				}},
			},
		},
	}

	res := proxy.DedupSupersededTools(mustMarshalJSON(t, payload), testOpts())
	if !res.Rewritten || res.SupersededItems != 1 {
		t.Fatalf("expected 1 superseded item (img.png with inlineData skipped), got %+v", res)
	}
	contents := extractContents(t, res.Body, true)
	if len(contents) != 9 {
		t.Fatalf("content count changed: %d", len(contents))
	}

	parts := contents[2]["parts"].([]any)
	if len(parts) != 2 {
		t.Fatalf("sibling part dropped: %d", len(parts))
	}
	p0 := parts[0].(map[string]any)
	if p0["thoughtSignature"] != "sig-camel-123" || p0["thought_signature"] != "sig-snake-456" || p0["extraPartKey"] != "keep-me" {
		t.Fatalf("part sibling keys/signatures corrupted: %#v", p0)
	}
	resp := p0["function_response"].(map[string]any)["response"].(map[string]any)
	if resp["extraResp"] != true {
		t.Fatalf("response sibling key dropped: %#v", resp)
	}
	if !strings.HasPrefix(resp["result"].(string), "[Superseded read_file (/repo/x.go, lines 1-200, 10000 bytes)") {
		t.Fatalf("unexpected superseded result: %q", resp["result"])
	}
	mediaGot := partTextField(t, contents[4], 0, "functionResponse", "output")
	if strings.HasPrefix(mediaGot, "[Superseded") {
		t.Fatal("expected inlineData functionResponse never to be touched")
	}
}

func TestServerDedupToolsStatsAndDefaultOff(t *testing.T) {
	var seenBodies [][]byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenBodies = append(seenBodies, b)
		_, _ = w.Write([]byte("OK"))
	}))
	t.Cleanup(upstream.Close)

	payload := mustMarshalJSON(t, map[string]any{
		"request": map[string]any{
			"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "read"}}},
				map[string]any{"role": "model", "parts": []any{callPart("functionCall", "1", "read_file", map[string]any{"Path": "/repo/f.go"})}},
				map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "1", "read_file", map[string]any{"output": readFileWithHeader(1, 100, 100, 12000)})}},
				map[string]any{"role": "model", "parts": []any{map[string]any{"text": "ok"}}},
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "edit"}}},
				map[string]any{"role": "model", "parts": []any{callPart("functionCall", "2", "edit_file", map[string]any{"Path": "/repo/f.go"})}},
				map[string]any{"role": "user", "parts": []any{respPart("functionResponse", "2", "edit_file", map[string]any{"output": "ok"})}},
			},
		},
	})

	cfgOff := proxy.DefaultConfig()
	cfgOff.ListenAddr = "127.0.0.1:0"
	cfgOff.UpstreamURL, _ = proxy.ParseUpstreamURL(upstream.URL)
	cfgOff.GzipLevel = 0
	srvOff, err := proxy.Start(cfgOff, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvOff.Close)

	resp, err := http.Post(srvOff.URL()+"/v1internal:generateContent", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !bytes.Equal(seenBodies[0], payload) {
		t.Fatal("expected DedupTools=false to forward payload unchanged")
	}

	cfgOn := proxy.DefaultConfig()
	cfgOn.ListenAddr = "127.0.0.1:0"
	cfgOn.UpstreamURL, _ = proxy.ParseUpstreamURL(upstream.URL)
	cfgOn.GzipLevel = 0
	cfgOn.DedupTools = true
	srvOn, err := proxy.Start(cfgOn, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvOn.Close)

	resp, err = http.Post(srvOn.URL()+"/v1internal:generateContent", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !bytes.Contains(seenBodies[1], []byte("[Superseded read_file (/repo/f.go, lines 1-100, 12000 bytes)")) {
		t.Fatalf("expected rewritten placeholder in upstream body, got len=%d", len(seenBodies[1]))
	}
	snap := srvOn.Stats()
	if !snap.DedupTools || snap.ToolDedupRequests != 1 || snap.ToolDedupItems != 1 || snap.SavedToolDedupBytes == 0 {
		t.Fatalf("unexpected dedup tool stats: %+v", snap)
	}
}
