package proxy_test

import (
	"runtime/debug"
	"testing"

	"github.com/dzshzx/agy-proxy/internal/proxy"
)

func TestResolveVersion(t *testing.T) {
	vcsInfo := &debug.BuildInfo{
		Main: debug.Module{Version: "(devel)"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "96dc9c2b1234567890abcdef1234567890abcdef"},
			{Key: "vcs.time", Value: "2026-12-21T09:50:12Z"},
			{Key: "vcs.modified", Value: "false"},
		},
	}

	cases := []struct {
		name     string
		injected string
		info     *debug.BuildInfo
		want     string
	}{
		{
			name:     "ldflags release version wins over BuildInfo",
			injected: "v0.2.0",
			info:     vcsInfo,
			want:     "0.2.0",
		},
		{
			name:     "plain ldflags semver preserved",
			injected: "0.2.1",
			info:     vcsInfo,
			want:     "0.2.1",
		},
		{
			name:     "go install module version used when not injected",
			injected: "",
			info:     &debug.BuildInfo{Main: debug.Module{Version: "v0.2.0"}},
			want:     "0.2.0",
		},
		{
			name:     "go install pseudo version used when not injected",
			injected: "",
			info:     &debug.BuildInfo{Main: debug.Module{Version: "v0.1.1-0.20261221095012-96dc9c2b1234"}},
			want:     "0.1.1-0.20261221095012-96dc9c2b1234",
		},
		{
			name:     "local git build formats date and short commit",
			injected: "",
			info:     vcsInfo,
			want:     "dev+20261221-96dc9c2",
		},
		{
			name:     "dirty local git build appends -dirty",
			injected: "dev",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "96dc9c2b1234567890"},
					{Key: "vcs.time", Value: "2026-12-21T09:50:12Z"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "dev+20261221-96dc9c2-dirty",
		},
		{
			name:     "vcs revision without valid time omits date",
			injected: "",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "abcdef12345"},
				},
			},
			want: "dev+abcdef1",
		},
		{
			name:     "non-numeric v prefix is preserved",
			injected: "vnext",
			info:     nil,
			want:     "vnext",
		},
		{
			name:     "vdev is not stripped to dev",
			injected: "vdev",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "v0.3.0"},
			},
			want: "vdev",
		},
		{
			name:     "missing build info falls back to dev",
			injected: "",
			info:     nil,
			want:     "dev",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := proxy.ResolveVersion(tc.injected, tc.info); got != tc.want {
				t.Fatalf("ResolveVersion(%q) = %q, want %q", tc.injected, got, tc.want)
			}
		})
	}

	if proxy.Version == "" {
		t.Fatalf("expected init() to populate a non-empty Version")
	}
}
