package version

import (
	"runtime/debug"
	"testing"
)

func TestFromBuildInfo(t *testing.T) {
	info := func(settings ...debug.BuildSetting) *debug.BuildInfo { return &debug.BuildInfo{Settings: settings} }
	for _, c := range []struct {
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{nil, false, "dev"},
		{info(), true, "dev"},
		{info(debug.BuildSetting{Key: "vcs.revision", Value: "1d92ddd0a1b2c3"}), true, "dev+1d92ddd"},
		{info(debug.BuildSetting{Key: "vcs.revision", Value: "1d92ddd0a1b2c3"}, debug.BuildSetting{Key: "vcs.modified", Value: "true"}), true, "dev+1d92ddd-dirty"},
	} {
		if got := fromBuildInfo(c.info, c.ok); got != c.want {
			t.Errorf("fromBuildInfo = %q, want %q", got, c.want)
		}
	}
}

func TestFromUserAgent(t *testing.T) {
	for ua, want := range map[string]string{
		"runner-orchard/v0.2.0":      "v0.2.0",
		"runner-orchard/dev+1d92ddd": "dev+1d92ddd",
		"runner-orchard":             "",
		"Go-http-client/1.1":         "",
		"runner-orchard/v1 <script>": "",
		"runner-orchard/":            "",
	} {
		if got := FromUserAgent(ua); got != want {
			t.Errorf("FromUserAgent(%q) = %q, want %q", ua, got, want)
		}
	}
	if FromUserAgent(UserAgent()) != String() {
		t.Error("UserAgent does not round-trip")
	}
}
