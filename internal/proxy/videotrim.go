package proxy

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultVideoTrimMinBytes  = 256 << 10 // 256 KiB raw video threshold
	defaultVideoTrimCacheMax  = 64 << 20  // 64 MiB total cached base64 output
	defaultVideoTrimCacheCap  = 64        // max cached entries
	defaultVideoTrimTimeout   = 30 * time.Second
	defaultVideoTrimMaxJobs   = 2
	maxFFmpegStderrBytes      = 4096
	minVideoTrimSavingBytes   = 16 << 10 // require at least 16 KiB saved
	minVideoTrimSavingPercent = 10       // and at least 10% smaller than original
)

type VideoMetadataSpec struct {
	HasStart   bool
	Start      time.Duration
	HasEnd     bool
	End        time.Duration
	FPS        float64
	StripAudio bool
	NoFrames   bool
}

func (s VideoMetadataSpec) Eligible() bool {
	if s.NoFrames {
		return false
	}
	if s.HasEnd && s.End <= 0 {
		return false
	}
	if s.HasStart && s.HasEnd && s.End <= s.Start {
		return false
	}
	return (s.HasStart && s.Start > 0) || (s.HasEnd && s.End > 0) || s.FPS > 0 || s.StripAudio
}

func meetsVideoTrimSavings(origB64Len, trimmedRawLen int) bool {
	if origB64Len <= 0 || trimmedRawLen <= 0 {
		return false
	}
	encLen := base64.StdEncoding.EncodedLen(trimmedRawLen)
	if encLen >= origB64Len {
		return false
	}
	saved := origB64Len - encLen
	return saved >= minVideoTrimSavingBytes && int64(saved)*100 >= int64(origB64Len)*minVideoTrimSavingPercent
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

type trimCacheKey struct {
	sha        [32]byte
	startMs    int64
	endMs      int64
	hasStart   bool
	hasEnd     bool
	fpsMilli   int64
	stripAudio bool
}

type trimCacheEntry struct {
	key        trimCacheKey
	trimmedB64 string
	skipped    bool
	sizeBytes  int
}

type trimInflight struct {
	done       chan struct{}
	trimmedB64 string
	skipped    bool
	canceled   bool
	cached     bool
}

// VideoTrimmer trims/resamples video inlineData payloads using ffmpeg according to
// Gemini videoMetadata (startOffset, endOffset, fps, contentLayers) with a bounded
// in-memory LRU cache so repeated stateless tool turns stay byte-deterministic and fast.
type VideoTrimmer struct {
	ffmpegBin  string
	timeout    time.Duration
	maxBytes   int
	maxEntries int
	sem        chan struct{}

	mu         sync.Mutex
	availOnce  sync.Once
	ffmpegPath string
	resolveErr error
	cacheList  *list.List
	cacheMap   map[trimCacheKey]*list.Element
	cacheBytes int
	inflight   map[trimCacheKey]*trimInflight

	// testHook allows unit tests to intercept ffmpeg execution deterministically.
	testHook func(ctx context.Context, rawVideo []byte, spec VideoMetadataSpec) ([]byte, error)
}

func NewVideoTrimmer(ffmpegBin string) *VideoTrimmer {
	bin := strings.TrimSpace(ffmpegBin)
	if bin == "" {
		bin = "ffmpeg"
	}
	return &VideoTrimmer{
		ffmpegBin:  bin,
		timeout:    defaultVideoTrimTimeout,
		maxBytes:   defaultVideoTrimCacheMax,
		maxEntries: defaultVideoTrimCacheCap,
		sem:        make(chan struct{}, defaultVideoTrimMaxJobs),
		cacheList:  list.New(),
		cacheMap:   make(map[trimCacheKey]*list.Element),
		inflight:   make(map[trimCacheKey]*trimInflight),
	}
}

func (vt *VideoTrimmer) resolveFFmpeg() string {
	vt.availOnce.Do(func() {
		path, err := exec.LookPath(vt.ffmpegBin)
		if err == nil {
			vt.ffmpegPath = path
		} else {
			vt.resolveErr = err
		}
	})
	return vt.ffmpegPath
}

func (vt *VideoTrimmer) available() bool {
	return vt != nil && (vt.testHook != nil || vt.resolveFFmpeg() != "")
}

// TrimBase64 returns (trimmedB64, cacheHit, ok). When ok is false, the caller keeps the original blob.
func (vt *VideoTrimmer) TrimBase64(ctx context.Context, b64Data string, spec VideoMetadataSpec) (trimmedB64 string, cacheHit bool, ok bool) {
	return vt.trimBase64Bytes(ctx, []byte(b64Data), spec)
}

func (vt *VideoTrimmer) trimBase64Bytes(ctx context.Context, b64Data []byte, spec VideoMetadataSpec) (trimmedB64 string, cacheHit bool, ok bool) {
	if !vt.available() || !spec.Eligible() || len(b64Data) == 0 {
		return "", false, false
	}

	key := trimCacheKey{
		sha:        sha256.Sum256(b64Data),
		startMs:    spec.Start.Milliseconds(),
		endMs:      spec.End.Milliseconds(),
		hasStart:   spec.HasStart,
		hasEnd:     spec.HasEnd,
		fpsMilli:   int64(math.Round(spec.FPS * 1000)),
		stripAudio: spec.StripAudio,
	}

	for {
		vt.mu.Lock()
		if el, found := vt.cacheMap[key]; found {
			vt.cacheList.MoveToFront(el)
			ent := el.Value.(*trimCacheEntry)
			vt.mu.Unlock()
			if ent.skipped {
				return "", true, false
			}
			return ent.trimmedB64, true, true
		}
		if call, waiting := vt.inflight[key]; waiting {
			vt.mu.Unlock()
			select {
			case <-call.done:
				if call.canceled {
					if ctx.Err() != nil {
						return "", false, false
					}
					continue
				}
				if !call.skipped {
					return call.trimmedB64, true, true
				}
				return "", call.cached, false
			case <-ctx.Done():
				return "", false, false
			}
		}
		call := &trimInflight{done: make(chan struct{})}
		vt.inflight[key] = call
		vt.mu.Unlock()

		var resultB64 string
		skipped := true
		cacheable := false
		defer func() {
			canceled := ctx.Err() != nil
			cached := !canceled && cacheable

			vt.mu.Lock()
			delete(vt.inflight, key)
			if cached {
				vt.putCacheLocked(key, resultB64, skipped)
			}
			vt.mu.Unlock()

			call.trimmedB64 = resultB64
			call.skipped = skipped
			call.canceled = canceled
			call.cached = cached
			close(call.done)
		}()

		trimmedRaw, cacheableSkip, err := vt.runTrimFromBase64(ctx, b64Data, spec)
		if err != nil || len(trimmedRaw) == 0 {
			cacheable = cacheableSkip
			return "", false, false
		}
		if !meetsVideoTrimSavings(len(b64Data), len(trimmedRaw)) {
			cacheable = true
			return "", false, false
		}

		resultB64 = base64.StdEncoding.EncodeToString(trimmedRaw)
		skipped = false
		cacheable = true
		return resultB64, false, true
	}
}

func (vt *VideoTrimmer) putCacheLocked(key trimCacheKey, trimmedB64 string, skipped bool) {
	if el, exists := vt.cacheMap[key]; exists {
		vt.cacheList.MoveToFront(el)
		return
	}
	sz := len(trimmedB64)
	if sz > vt.maxBytes {
		return
	}
	ent := &trimCacheEntry{
		key:        key,
		trimmedB64: trimmedB64,
		skipped:    skipped,
		sizeBytes:  sz,
	}
	el := vt.cacheList.PushFront(ent)
	vt.cacheMap[key] = el
	vt.cacheBytes += sz

	for (vt.cacheBytes > vt.maxBytes || vt.cacheList.Len() > vt.maxEntries) && vt.cacheList.Len() > 1 {
		oldest := vt.cacheList.Back()
		if oldest == nil {
			break
		}
		oe := oldest.Value.(*trimCacheEntry)
		vt.cacheList.Remove(oldest)
		delete(vt.cacheMap, oe.key)
		vt.cacheBytes -= oe.sizeBytes
	}
}

func (vt *VideoTrimmer) runTrimFromBase64(ctx context.Context, b64Data []byte, spec VideoMetadataSpec) (trimmedRaw []byte, cacheableSkip bool, err error) {
	if vt.testHook != nil {
		rawVideo := make([]byte, base64.StdEncoding.DecodedLen(len(b64Data)))
		n, err := base64.StdEncoding.Decode(rawVideo, b64Data)
		if err != nil || n == 0 {
			return nil, true, fmt.Errorf("invalid base64 video payload: %w", err)
		}
		out, err := vt.testHook(ctx, rawVideo[:n], spec)
		if err != nil {
			return nil, false, err
		}
		if len(out) == 0 {
			return nil, true, nil
		}
		return out, false, nil
	}
	select {
	case vt.sem <- struct{}{}:
		defer func() { <-vt.sem }()
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}

	trimCtx, cancel := context.WithTimeout(ctx, vt.timeout)
	defer cancel()

	inFile, err := os.CreateTemp("", "agy-proxy-in-*.mp4")
	if err != nil {
		return nil, false, err
	}
	inPath := inFile.Name()
	defer func() { _ = os.Remove(inPath) }()

	// Stream base64 decoding directly to disk so large video payloads never occupy
	// an extra full decoded buffer in Go heap.
	n, err := io.Copy(inFile, base64.NewDecoder(base64.StdEncoding, bytes.NewReader(b64Data)))
	if err != nil || n == 0 {
		_ = inFile.Close()
		if err != nil {
			var corrupt base64.CorruptInputError
			return nil, errors.As(err, &corrupt), err
		}
		return nil, true, fmt.Errorf("empty decoded video payload")
	}
	if err := inFile.Close(); err != nil {
		return nil, false, err
	}

	outFile, err := os.CreateTemp("", "agy-proxy-out-*.mp4")
	if err != nil {
		return nil, false, err
	}
	outPath := outFile.Name()
	_ = outFile.Close()
	defer func() { _ = os.Remove(outPath) }()

	args := buildFFmpegTrimArgs(inPath, outPath, spec)
	cmd := exec.CommandContext(trimCtx, vt.resolveFFmpeg(), args...)
	stderr := &limitedBuffer{max: maxFFmpegStderrBytes}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if trimCtx.Err() != nil || ctx.Err() != nil {
			return nil, false, fmt.Errorf("ffmpeg trim aborted: %w (%s)", err, strings.TrimSpace(stderr.String()))
		}
		var exitErr *exec.ExitError
		return nil, errors.As(err, &exitErr), fmt.Errorf("ffmpeg trim failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	// Check output size before reading into memory so non-shrinking or empty clips
	// never allocate heap buffers for raw bytes and base64 encoding.
	fi, err := os.Stat(outPath)
	if err != nil {
		return nil, false, err
	}
	outSize := fi.Size()
	if outSize < 2048 || outSize >= int64(len(b64Data)) || !meetsVideoTrimSavings(len(b64Data), int(outSize)) {
		return nil, true, nil
	}

	trimmed, err := os.ReadFile(outPath)
	if err != nil {
		return nil, false, err
	}
	// Reject empty/0-frame MP4 containers (e.g. out-of-range startOffset past EOF).
	if len(trimmed) < 2048 || !bytes.Contains(trimmed, []byte("ftyp")) || !bytes.Contains(trimmed, []byte("mdat")) {
		return nil, true, fmt.Errorf("ffmpeg produced incomplete mp4 (%d bytes)", len(trimmed))
	}
	return trimmed, false, nil
}

func buildFFmpegTrimArgs(inPath, outPath string, spec VideoMetadataSpec) []string {
	args := []string{"-y", "-hide_banner", "-loglevel", "error"}
	if spec.HasStart && spec.Start > 0 {
		args = append(args, "-ss", formatSeconds(spec.Start))
	}
	args = append(args, "-i", inPath)
	if spec.HasEnd && spec.End > 0 {
		dur := spec.End
		if spec.HasStart && spec.Start > 0 {
			dur = spec.End - spec.Start
		}
		if dur > 0 {
			args = append(args, "-t", formatSeconds(dur))
		}
	}

	args = append(args, "-map", "0:v:0")
	if !spec.StripAudio {
		args = append(args, "-map", "0:a:0?")
	}

	vfParts := make([]string, 0, 2)
	if spec.FPS > 0 {
		vfParts = append(vfParts, "fps="+strconv.FormatFloat(spec.FPS, 'f', -1, 64))
	}
	vfParts = append(vfParts, "scale=trunc(iw/2)*2:trunc(ih/2)*2")
	args = append(args, "-vf", strings.Join(vfParts, ","))

	args = append(args,
		"-c:v", "libx264",
		"-preset", "veryfast",
		"-crf", "24",
		"-pix_fmt", "yuv420p",
		"-threads", "2",
	)
	if spec.StripAudio {
		args = append(args, "-an")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "64k", "-flags:a", "+bitexact")
	}
	args = append(args,
		"-map_metadata", "-1",
		"-fflags", "+bitexact",
		"-flags:v", "+bitexact",
		"-movflags", "+faststart",
		outPath,
	)
	return args
}

func formatSeconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', 3, 64)
}

// ParseVideoMetadata parses Gemini Part.videoMetadata (camelCase or snake_case) into VideoMetadataSpec.
func ParseVideoMetadata(partMap map[string]json.RawMessage) (metaKey string, metaMap map[string]json.RawMessage, spec VideoMetadataSpec, ok bool) {
	k, raw, exists := lookupEitherKey(partMap, "videoMetadata", "video_metadata")
	if !exists {
		return "", nil, VideoMetadataSpec{}, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return "", nil, VideoMetadataSpec{}, false
	}

	if _, sRaw, hasS := lookupEitherKey(m, "startOffset", "start_offset"); hasS {
		if d, valid := parseProtoDurationJSON(sRaw); valid {
			spec.HasStart = true
			spec.Start = d
		}
	}
	if _, eRaw, hasE := lookupEitherKey(m, "endOffset", "end_offset"); hasE {
		if d, valid := parseProtoDurationJSON(eRaw); valid {
			spec.HasEnd = true
			spec.End = d
		}
	}
	if fpsRaw, hasFPS := m["fps"]; hasFPS {
		var fps float64
		if err := json.Unmarshal(fpsRaw, &fps); err == nil && fps > 0 && fps <= 60 && !math.IsNaN(fps) && !math.IsInf(fps, 0) {
			spec.FPS = fps
		}
	}
	if _, clRaw, hasCL := lookupEitherKey(m, "contentLayers", "content_layers"); hasCL {
		spec.StripAudio, spec.NoFrames = parseContentLayers(clRaw)
	}
	return k, m, spec, true
}

func parseProtoDurationJSON(raw json.RawMessage) (time.Duration, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, false
	}
	return d, true
}

// parseContentLayers inspects Gemini videoMetadata.contentLayers and reports:
//   - stripAudio: all entries explicitly request frames only (1 / FRAMES)
//   - noFrames: all entries explicitly request non-frame layers (2 / AUDIO, 3 / TRANSCRIPT)
func parseContentLayers(raw json.RawMessage) (stripAudio, noFrames bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		return false, false
	}
	sawFrames := false
	sawNonFrames := false
	for _, it := range items {
		var n int
		if err := json.Unmarshal(it, &n); err == nil {
			switch n {
			case 1:
				sawFrames = true
			case 2, 3:
				sawNonFrames = true
			default:
				return false, false
			}
			continue
		}
		var s string
		if err := json.Unmarshal(it, &s); err == nil {
			switch strings.ToUpper(strings.TrimSpace(s)) {
			case "FRAMES", "VIDEO_CONTENT_LAYER_FRAMES":
				sawFrames = true
			case "AUDIO", "VIDEO_CONTENT_LAYER_AUDIO", "TRANSCRIPT", "VIDEO_CONTENT_LAYER_TRANSCRIPT":
				sawNonFrames = true
			default:
				return false, false
			}
			continue
		}
		return false, false
	}
	return sawFrames && !sawNonFrames, !sawFrames && sawNonFrames
}

func isVideoOffsetKey(k string) bool {
	switch k {
	case "startOffset", "start_offset", "endOffset", "end_offset":
		return true
	default:
		return false
	}
}

func rewriteTrimmedVideoPart(origPart map[string]json.RawMessage, trimmedB64 string, metaKey string, metaMap map[string]json.RawMessage, stripOffsets bool) map[string]any {
	out := make(map[string]any, len(origPart))
	for k, v := range origPart {
		out[k] = v
	}

	inlineKey, inlineRaw, exists := lookupEitherKey(origPart, "inlineData", "inline_data")
	if exists {
		var blobMap map[string]json.RawMessage
		if err := json.Unmarshal(inlineRaw, &blobMap); err == nil {
			blobOut := make(map[string]any, len(blobMap))
			for k, v := range blobMap {
				blobOut[k] = v
			}
			if _, hasSnake := blobMap["mime_type"]; hasSnake {
				blobOut["mime_type"] = "video/mp4"
			} else {
				blobOut["mimeType"] = "video/mp4"
			}
			blobOut["data"] = trimmedB64
			out[inlineKey] = blobOut
		}
	}

	if stripOffsets && metaKey != "" && len(metaMap) > 0 {
		metaOut := make(map[string]any, len(metaMap))
		for k, v := range metaMap {
			if isVideoOffsetKey(k) {
				continue
			}
			metaOut[k] = v
		}
		if len(metaOut) == 0 {
			delete(out, metaKey)
		} else {
			out[metaKey] = metaOut
		}
	}
	return out
}
