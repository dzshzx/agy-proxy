package proxy

import (
	"compress/gzip"
	"fmt"
	"net"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	DefaultServeAddr         = "127.0.0.1:18320"
	DefaultCloudCodeUpstream = "https://daily-cloudcode-pa.googleapis.com"
	DefaultGzipMinBytes      = 1024
	DefaultOffloadKeepTurns  = 1
	DefaultOffloadMinBytes   = 4096
	DefaultOffloadTurnBudget = 32 << 20 // 32 MiB of base64 media within active turns
	DefaultOffloadMaxBody    = 256 << 20
	DefaultFFmpegBin         = "ffmpeg"
	StatusPath               = "/_agy_proxy/status"

	EnvSavedUpstreamProxy = "AGY_PROXY_SAVED_UPSTREAM"
)

var defaultTelemetryBlockedHosts = []string{
	"play.googleapis.com",
}

type Config struct {
	ListenAddr            string
	UpstreamURL           *url.URL
	UpstreamProxyURL      *url.URL
	GzipLevel             int
	GzipMinBytes          int
	BlockTelemetry        bool
	BlockedHosts          []string
	OffloadMedia          bool
	OffloadKeepTurns      int
	OffloadMinBytes       int
	OffloadTurnBudget     int
	OffloadMaxBody        int
	DedupTools            bool
	TrimVideo             bool
	VideoTrimMinBytes     int
	FFmpegBin             string
	TierOverrides         TierOverrides
	LogRequests           bool
	DialTimeout           time.Duration
	ResponseHeaderTimeout time.Duration
	SSEIdleTimeout        time.Duration
}

func DefaultConfig() Config {
	u, _ := url.Parse(DefaultCloudCodeUpstream)
	return Config{
		ListenAddr:        DefaultServeAddr,
		UpstreamURL:       u,
		GzipLevel:         gzip.DefaultCompression,
		GzipMinBytes:      DefaultGzipMinBytes,
		BlockTelemetry:    true,
		BlockedHosts:      slices.Clone(defaultTelemetryBlockedHosts),
		OffloadMedia:      false,
		OffloadKeepTurns:  DefaultOffloadKeepTurns,
		OffloadMinBytes:   DefaultOffloadMinBytes,
		OffloadTurnBudget: DefaultOffloadTurnBudget,
		OffloadMaxBody:    DefaultOffloadMaxBody,
		DedupTools:        false,
		TrimVideo:         false,
		VideoTrimMinBytes: DefaultVideoTrimMinBytes,
		FFmpegBin:         DefaultFFmpegBin,
		DialTimeout:       20 * time.Second,
	}
}

func ParseUpstreamURL(raw string) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" {
		raw = DefaultCloudCodeUpstream
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid upstream URL %q", raw)
	}
	return u, nil
}

func ParseProxyURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid upstream proxy URL %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported upstream proxy scheme %q", u.Scheme)
	}
	return u, nil
}

// DetectAmbientUpstreamProxy resolves the host's external proxy from ambient environment
// variables before agy-proxy overrides HTTPS_PROXY for child agy processes.
func DetectAmbientUpstreamProxy() *url.URL {
	if saved, ok := lookupEnvCaseAware(EnvSavedUpstreamProxy); ok {
		u, err := ParseProxyURL(saved)
		if err == nil {
			return u
		}
		return nil
	}
	for _, key := range []string{
		"HTTPS_PROXY",
		"https_proxy",
		"ALL_PROXY",
		"all_proxy",
		"HTTP_PROXY",
		"http_proxy",
	} {
		if val := strings.TrimSpace(os.Getenv(key)); val != "" {
			if u, err := ParseProxyURL(val); err == nil {
				return u
			}
		}
	}
	return nil
}

func lookupEnvCaseAware(targetKey string) (string, bool) {
	if v, ok := os.LookupEnv(targetKey); ok {
		return v, true
	}
	if runtime.GOOS != "windows" {
		return "", false
	}
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, targetKey) {
			return v, true
		}
	}
	return "", false
}

// ChildProxyEnv constructs the child process environment with loopback NO_PROXY entries
// and, when injectHTTPSProxy is true, points HTTPS_PROXY at proxyURL while preserving
// the original external upstream proxy in EnvSavedUpstreamProxy for nested invocations.
func ChildProxyEnv(baseEnv []string, proxyURL string, upstreamProxy *url.URL, injectHTTPSProxy bool, extraOverrides ...string) []string {
	var collectedNoProxy []string
	filtered := make([]string, 0, len(baseEnv)+len(extraOverrides)+5)

	overrideKeys := make([]string, 0, len(extraOverrides))
	for _, kv := range extraOverrides {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overrideKeys = append(overrideKeys, k)
		}
	}

	matchKey := func(a, b string) bool {
		if runtime.GOOS == "windows" {
			return strings.EqualFold(a, b)
		}
		return a == b
	}

	for _, kv := range baseEnv {
		key, val, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if slices.ContainsFunc(overrideKeys, func(okKey string) bool { return matchKey(key, okKey) }) {
			continue
		}
		if strings.EqualFold(key, "NO_PROXY") {
			collectedNoProxy = append(collectedNoProxy, val)
			continue
		}
		if injectHTTPSProxy && (strings.EqualFold(key, "HTTPS_PROXY") || strings.EqualFold(key, EnvSavedUpstreamProxy)) {
			continue
		}
		filtered = append(filtered, kv)
	}

	var proxyHost string
	if u, err := url.Parse(proxyURL); err == nil {
		proxyHost = u.Hostname()
	}
	mergedNoProxy := MergeNoProxy(strings.Join(collectedNoProxy, ","), "", proxyHost)
	if runtime.GOOS == "windows" {
		filtered = append(filtered, "NO_PROXY="+mergedNoProxy)
	} else {
		filtered = append(filtered,
			"NO_PROXY="+mergedNoProxy,
			"no_proxy="+mergedNoProxy,
		)
	}
	filtered = append(filtered, extraOverrides...)

	if injectHTTPSProxy {
		saved := ""
		if upstreamProxy != nil {
			saved = upstreamProxy.String()
		}
		filtered = append(filtered, EnvSavedUpstreamProxy+"="+saved)
		if runtime.GOOS == "windows" {
			filtered = append(filtered, "HTTPS_PROXY="+proxyURL)
		} else {
			filtered = append(filtered,
				"HTTPS_PROXY="+proxyURL,
				"https_proxy="+proxyURL,
			)
		}
	}
	return filtered
}

// Validate normalizes bounds and drops self-referential upstream proxy settings
// that point back to the local listener address.
func (c *Config) Validate(actualListenAddr string) error {
	if c.UpstreamURL == nil {
		u, err := ParseUpstreamURL(DefaultCloudCodeUpstream)
		if err != nil {
			return err
		}
		c.UpstreamURL = u
	}
	if c.GzipLevel < gzip.DefaultCompression || c.GzipLevel > gzip.BestCompression {
		return fmt.Errorf("gzip level %d out of range [-1, 9]", c.GzipLevel)
	}
	if c.GzipMinBytes < 0 {
		return fmt.Errorf("gzip min-bytes %d must be >= 0", c.GzipMinBytes)
	}
	if c.OffloadKeepTurns < 0 {
		c.OffloadKeepTurns = 0
	}
	if c.OffloadMinBytes < 0 {
		c.OffloadMinBytes = 0
	}
	if c.OffloadMaxBody <= 0 {
		c.OffloadMaxBody = DefaultOffloadMaxBody
	}
	if c.OffloadTurnBudget < 0 {
		c.OffloadTurnBudget = 0
	}
	if c.VideoTrimMinBytes < 0 {
		c.VideoTrimMinBytes = 0
	}
	if strings.TrimSpace(c.FFmpegBin) == "" {
		c.FFmpegBin = DefaultFFmpegBin
	}
	if c.DialTimeout <= 0 {
		c.DialTimeout = 20 * time.Second
	}
	if err := validateMillisDuration("response-header-timeout", c.ResponseHeaderTimeout); err != nil {
		return err
	}
	if err := validateMillisDuration("sse-idle-timeout", c.SSEIdleTimeout); err != nil {
		return err
	}
	if c.UpstreamProxyURL != nil && actualListenAddr != "" && SameLoopbackEndpoint(c.UpstreamProxyURL.Host, actualListenAddr) {
		c.UpstreamProxyURL = nil
	}
	c.TierOverrides = c.TierOverrides.Normalized()
	return nil
}

func validateMillisDuration(name string, d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("%s %s must be >= 0", name, d)
	}
	if d != 0 && (d < time.Millisecond || d%time.Millisecond != 0) {
		return fmt.Errorf("%s %s must be 0 or a whole multiple of 1ms", name, d)
	}
	return nil
}

func SameLoopbackEndpoint(hostPortA, hostPortB string) bool {
	ha, pa, errA := net.SplitHostPort(hostPortA)
	hb, pb, errB := net.SplitHostPort(hostPortB)
	if errA != nil || errB != nil || pa != pb || pa == "" {
		return false
	}
	return isLoopbackHost(ha) && isLoopbackHost(hb)
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	switch h {
	case "", "localhost", "0.0.0.0", "::":
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// NormalizeClientDialURL converts a listen address or status target (such as ":18320",
// "0.0.0.0:18320", "[::]:18320", "127.0.0.1:18320", or "http://127.0.0.1:18320/")
// into a concrete client-reachable "http://host:port" base URL.
func NormalizeClientDialURL(raw string) (string, error) {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return "", fmt.Errorf("empty address")
	}
	if strings.HasPrefix(s, ":") {
		s = "127.0.0.1" + s
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("invalid daemon address %q", raw)
	}
	host, port, splitErr := net.SplitHostPort(u.Host)
	if splitErr != nil {
		host = strings.Trim(u.Host, "[]")
		if host == "" {
			return "", fmt.Errorf("invalid daemon address %q", raw)
		}
	}
	switch strings.ToLower(strings.Trim(host, "[]")) {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	if port != "" {
		u.Host = net.JoinHostPort(host, port)
	} else {
		u.Host = host
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// MergeNoProxy combines both NO_PROXY and no_proxy entries without dropping
// unique hosts from either variable, and ensures loopback hosts are present.
func MergeNoProxy(upper, lower string, extra ...string) string {
	var items []string
	add := func(raw string) {
		for part := range strings.SplitSeq(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if !slices.ContainsFunc(items, func(existing string) bool {
				return strings.EqualFold(existing, trimmed)
			}) {
				items = append(items, trimmed)
			}
		}
	}
	add(upper)
	add(lower)
	add("127.0.0.1,localhost,::1")
	for _, e := range extra {
		add(e)
	}
	return strings.Join(items, ",")
}
