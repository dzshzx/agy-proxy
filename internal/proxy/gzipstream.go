package proxy

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"sync"
)

const (
	streamChunkSize      = 32 * 1024
	maxPooledOutBufCap   = 256 * 1024
	shortBodyMaxRatioPct = 98
)

// Indexed by (level + 1): index 0 is gzip.DefaultCompression (-1), indices 2..10 are levels 1..9.
var gzipPools [11]sync.Pool

func init() {
	initLevelPool := func(idx, level int) {
		gzipPools[idx].New = func() any {
			gw, _ := gzip.NewWriterLevel(io.Discard, level)
			return gw
		}
	}
	initLevelPool(0, gzip.DefaultCompression)
	for lvl := gzip.BestSpeed; lvl <= gzip.BestCompression; lvl++ {
		initLevelPool(lvl+1, lvl)
	}
}

func getGzipPool(level int) *sync.Pool {
	if level >= gzip.BestSpeed && level <= gzip.BestCompression {
		return &gzipPools[level+1]
	}
	return &gzipPools[0]
}

var (
	chunkBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, streamChunkSize)
			return &b
		},
	}
	outBufPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 64*1024))
		},
	}
)

func GetCopyBuf() *[]byte {
	return chunkBufPool.Get().(*[]byte)
}

func PutCopyBuf(bp *[]byte) {
	if bp == nil || cap(*bp) < streamChunkSize {
		return
	}
	*bp = (*bp)[:streamChunkSize]
	chunkBufPool.Put(bp)
}

type DoneFunc func(rawBytes, sentBytes int64, compressed bool)

// PrepareRequestBody inspects the request stream using a pooled 32 KiB probe buffer:
//   - Empty bodies (nil, http.NoBody, ContentLength == 0, or 0-byte EOF) return nil body with newLen == 0
//     so Go's net/http preserves standard empty-body framing and stale-connection retries.
//   - Known-small or runtime-small (< minBytes) bodies are sent uncompressed with exact ContentLength.
//   - Small-to-medium bodies (<= 32 KiB) that fit completely in the probe are compressed in-place;
//     incompressible high-entropy small bodies automatically fall back to raw passthrough with exact ContentLength.
//   - Large bodies (> 32 KiB, up to arbitrary multi-hundred-MiB sizes) stream through a pull-based
//     pooled gzip.Writer with constant (< 90 KiB) heap usage and ContentLength = -1.
func PrepareRequestBody(
	src io.ReadCloser,
	contentLength int64,
	level int,
	minBytes int,
	onDone DoneFunc,
) (body io.ReadCloser, newLen int64, compressed bool, err error) {
	if src == nil || src == http.NoBody || contentLength == 0 {
		if src != nil && src != http.NoBody {
			_ = src.Close()
		}
		if onDone != nil {
			onDone(0, 0, false)
		}
		return nil, 0, false, nil
	}
	if level == gzip.NoCompression || (contentLength > 0 && contentLength < int64(minBytes)) {
		return newCountingReadCloser(src, onDone), contentLength, false, nil
	}

	probePtr := GetCopyBuf()
	probe := *probePtr
	readN, readErr := readUpTo(src, probe)
	if readErr != nil && readErr != io.EOF {
		PutCopyBuf(probePtr)
		_ = src.Close()
		return nil, 0, false, readErr
	}

	// Entire request body fit inside the 32 KiB pooled probe buffer.
	if readErr == io.EOF {
		_ = src.Close()
		if readN == 0 {
			PutCopyBuf(probePtr)
			if onDone != nil {
				onDone(0, 0, false)
			}
			return nil, 0, false, nil
		}
		if readN < minBytes {
			return newPooledSliceBodyReader(probePtr, probe[:readN], onDone), int64(readN), false, nil
		}

		wpool := getGzipPool(level)
		outBuf := outBufPool.Get().(*bytes.Buffer)
		outBuf.Reset()

		gw := wpool.Get().(*gzip.Writer)
		gw.Reset(outBuf)
		_, werr := gw.Write(probe[:readN])
		cerr := gw.Close()
		gw.Reset(io.Discard)
		wpool.Put(gw)

		if werr != nil || cerr != nil || int64(outBuf.Len())*100 >= int64(readN)*shortBodyMaxRatioPct {
			recycleOutBuf(outBuf)
			return newPooledSliceBodyReader(probePtr, probe[:readN], onDone), int64(readN), false, nil
		}

		PutCopyBuf(probePtr)
		gzLen := int64(outBuf.Len())
		return newPooledBufferBodyReader(outBuf, int64(readN), onDone), gzLen, true, nil
	}

	// Body exceeds 32 KiB: switch to pull-based constant-memory streaming gzip.
	if minBytes > len(probe) {
		extra := make([]byte, minBytes)
		copy(extra, probe[:readN])
		PutCopyBuf(probePtr)
		moreN, rerr := readUpTo(src, extra[readN:])
		readN += moreN
		if rerr != nil && rerr != io.EOF {
			_ = src.Close()
			return nil, 0, false, rerr
		}
		if rerr == io.EOF {
			_ = src.Close()
			return newPooledSliceBodyReader(nil, extra[:readN], onDone), int64(readN), false, nil
		}
		streamBuf := GetCopyBuf()
		stream, serr := newGzipStreamReaderWithPrefix(src, extra[:readN], streamBuf, getGzipPool(level), onDone)
		if serr != nil {
			PutCopyBuf(streamBuf)
			_ = src.Close()
			return nil, 0, false, serr
		}
		return stream, -1, true, nil
	}

	stream, serr := newGzipStreamReaderWithPrefix(src, probe[:readN], probePtr, getGzipPool(level), onDone)
	if serr != nil {
		PutCopyBuf(probePtr)
		_ = src.Close()
		return nil, 0, false, serr
	}
	return stream, -1, true, nil
}

func readUpTo(src io.Reader, dst []byte) (int, error) {
	total := 0
	for total < len(dst) {
		n, err := src.Read(dst[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func recycleOutBuf(buf *bytes.Buffer) {
	if buf != nil && buf.Cap() <= maxPooledOutBufCap {
		buf.Reset()
		outBufPool.Put(buf)
	}
}

type countingReadCloser struct {
	mu        sync.Mutex
	rc        io.ReadCloser
	n         int64
	onDone    DoneFunc
	closeOnce sync.Once
	closeErr  error
}

func newCountingReadCloser(rc io.ReadCloser, onDone DoneFunc) *countingReadCloser {
	return &countingReadCloser{rc: rc, onDone: onDone}
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 {
		c.mu.Lock()
		c.n += int64(n)
		c.mu.Unlock()
	}
	return n, err
}

func (c *countingReadCloser) Close() error {
	// sync.Once guarantees src.Close() runs at most once AND all concurrent Close()
	// callers block until onDone finishes, preventing post-Close data races.
	c.closeOnce.Do(func() {
		c.closeErr = c.rc.Close()
		c.mu.Lock()
		total := c.n
		cb := c.onDone
		c.onDone = nil
		c.mu.Unlock()
		if cb != nil {
			cb(total, total, false)
		}
	})
	return c.closeErr
}

type pooledBodyReader struct {
	mu        sync.Mutex
	sr        bytes.Reader
	r         io.Reader
	bufPtr    *[]byte
	outBuf    *bytes.Buffer
	rawBytes  int64
	sentBytes int64
	onDone    DoneFunc
	closed    bool
	closeOnce sync.Once
}

func newPooledSliceBodyReader(bufPtr *[]byte, data []byte, onDone DoneFunc) *pooledBodyReader {
	pr := &pooledBodyReader{
		bufPtr:   bufPtr,
		rawBytes: int64(len(data)),
		onDone:   onDone,
	}
	pr.sr.Reset(data)
	pr.r = &pr.sr
	return pr
}

func newPooledBufferBodyReader(outBuf *bytes.Buffer, rawBytes int64, onDone DoneFunc) *pooledBodyReader {
	return &pooledBodyReader{
		r:        outBuf,
		outBuf:   outBuf,
		rawBytes: rawBytes,
		onDone:   onDone,
	}
}

func (r *pooledBodyReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.r == nil {
		return 0, io.EOF
	}
	n, err := r.r.Read(p)
	r.sentBytes += int64(n)
	return n, err
}

func (r *pooledBodyReader) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		bp := r.bufPtr
		outBuf := r.outBuf
		comp := outBuf != nil
		raw := r.rawBytes
		sent := r.sentBytes
		cb := r.onDone
		r.sr.Reset(nil)
		r.r = nil
		r.bufPtr = nil
		r.outBuf = nil
		r.onDone = nil
		r.mu.Unlock()

		PutCopyBuf(bp)
		recycleOutBuf(outBuf)
		if cb != nil {
			cb(raw, sent, comp)
		}
	})
	return nil
}

// gzipStreamReader pulls chunks from src on demand without spawning an extra goroutine
// or buffering the full request body, and serializes Read/Close against concurrent cancellation.
type gzipStreamReader struct {
	mu        sync.Mutex
	src       io.ReadCloser
	gw        *gzip.Writer
	wpool     *sync.Pool
	outBuf    *bytes.Buffer
	chunkPtr  *[]byte
	rawBytes  int64
	sentBytes int64
	srcEOF    bool
	closed    bool
	onDone    DoneFunc
	closeOnce sync.Once
	closeErr  error
}

func newGzipStreamReaderWithPrefix(
	src io.ReadCloser,
	prefix []byte,
	chunkPtr *[]byte,
	wpool *sync.Pool,
	onDone DoneFunc,
) (*gzipStreamReader, error) {
	outBuf := outBufPool.Get().(*bytes.Buffer)
	outBuf.Reset()
	gw := wpool.Get().(*gzip.Writer)
	gw.Reset(outBuf)

	if len(prefix) > 0 {
		if _, err := gw.Write(prefix); err != nil {
			gw.Reset(io.Discard)
			wpool.Put(gw)
			recycleOutBuf(outBuf)
			return nil, err
		}
	}

	return &gzipStreamReader{
		src:      src,
		gw:       gw,
		wpool:    wpool,
		outBuf:   outBuf,
		chunkPtr: chunkPtr,
		rawBytes: int64(len(prefix)),
		onDone:   onDone,
	}, nil
}

func (r *gzipStreamReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, io.EOF
	}

	for r.outBuf.Len() == 0 && !r.srcEOF {
		chunk := *r.chunkPtr
		n, err := r.src.Read(chunk)
		if n > 0 {
			r.rawBytes += int64(n)
			if _, werr := r.gw.Write(chunk[:n]); werr != nil {
				return 0, werr
			}
		}
		if err == io.EOF {
			r.srcEOF = true
			if cerr := r.gw.Close(); cerr != nil {
				return 0, cerr
			}
		} else if err != nil {
			return 0, err
		}
	}

	if r.outBuf.Len() == 0 {
		return 0, io.EOF
	}
	n, err := r.outBuf.Read(p)
	r.sentBytes += int64(n)
	return n, err
}

func (r *gzipStreamReader) Close() error {
	r.closeOnce.Do(func() {
		if r.src != nil {
			r.closeErr = r.src.Close()
		}

		r.mu.Lock()
		r.closed = true
		gw := r.gw
		wpool := r.wpool
		outBuf := r.outBuf
		chunkPtr := r.chunkPtr
		raw := r.rawBytes
		sent := r.sentBytes
		cb := r.onDone
		r.gw = nil
		r.outBuf = nil
		r.chunkPtr = nil
		r.onDone = nil
		r.mu.Unlock()

		if gw != nil {
			gw.Reset(io.Discard)
			wpool.Put(gw)
		}
		PutCopyBuf(chunkPtr)
		recycleOutBuf(outBuf)
		if cb != nil {
			cb(raw, sent, true)
		}
	})
	return r.closeErr
}
