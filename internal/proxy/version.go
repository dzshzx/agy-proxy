package proxy

import (
	"runtime/debug"
	"strings"
	"time"
)

// Version identifies the running binary. Release builds inject a semver string via
// -ldflags "-X github.com/dzshzx/agy-proxy/internal/proxy.Version=x.y.z".
// When left unset, init resolves the Go module version or embedded VCS revision.
var Version = ""

func init() {
	info, _ := debug.ReadBuildInfo()
	Version = ResolveVersion(Version, info)
}

// ResolveVersion picks the most specific build version from an ldflags-injected
// value and Go's embedded BuildInfo.
func ResolveVersion(injected string, info *debug.BuildInfo) string {
	if v := normalizeVersion(injected); v != "" && v != "dev" {
		return v
	}
	if info != nil {
		if v := normalizeVersion(info.Main.Version); v != "" && v != "(devel)" {
			return v
		}
		var rev, revTime string
		var modified bool
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = strings.TrimSpace(s.Value)
			case "vcs.time":
				revTime = strings.TrimSpace(s.Value)
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
		if rev != "" {
			short := rev
			if len(short) > 7 {
				short = short[:7]
			}
			var b strings.Builder
			b.WriteString("dev+")
			if t, err := time.Parse(time.RFC3339, revTime); err == nil {
				b.WriteString(t.UTC().Format("20060102"))
				b.WriteByte('-')
			}
			b.WriteString(short)
			if modified {
				b.WriteString("-dirty")
			}
			return b.String()
		}
	}
	return "dev"
}

func normalizeVersion(raw string) string {
	v := strings.TrimSpace(raw)
	if strings.HasPrefix(v, "v") && len(v) > 1 {
		v = v[1:]
	}
	return v
}
