package proxy_test

import (
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"testing"

	"github.com/dzshzx/agy-proxy/internal/proxy"
)

func BenchmarkPrepareRequestBody_Stream4MB(b *testing.B) {
	block := strings.Repeat(`{"role":"user","parts":[{"text":"func ServeHTTP(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }\n"}]}`, 36000)
	payload := []byte(block)

	for _, tc := range []struct {
		name  string
		level int
	}{
		{"Level1_BestSpeed", gzip.BestSpeed},
		{"Level6_Default", gzip.DefaultCompression},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			for b.Loop() {
				rc, _, _, err := proxy.PrepareRequestBody(
					io.NopCloser(bytes.NewReader(payload)),
					int64(len(payload)),
					tc.level,
					1024,
					nil,
				)
				if err != nil {
					b.Fatal(err)
				}
				bp := proxy.GetCopyBuf()
				_, _ = io.CopyBuffer(io.Discard, rc, *bp)
				proxy.PutCopyBuf(bp)
				_ = rc.Close()
			}
		})
	}
}

func BenchmarkOffloadFastPathNoMedia_4MB(b *testing.B) {
	payload := []byte(strings.Repeat(`{"role":"user","parts":[{"text":"pure code history without media "}]}`, 60000))
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		res := proxy.OffloadHistoricalMedia(payload, 1, 4096, 32<<20)
		if res.Rewritten {
			b.Fatal("unexpected rewrite")
		}
	}
}
