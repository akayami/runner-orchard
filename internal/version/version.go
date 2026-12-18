// Package version identifies the running Orchard build.
//
// Release builds set Version with
// -ldflags "-X github.com/akayami/runner-orchard/internal/version.Version=v1.2.3".
// Other builds fall back to the VCS revision Go embeds, so a local checkout
// still reports which commit it was built from.
package version

import (
	"regexp"
	"runtime/debug"
	"sync"
)

// Version is set at link time for release builds.
var Version string

var valid = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_-]{0,63}$`)

var resolved = sync.OnceValue(func() string {
	if valid.MatchString(Version) {
		return Version
	}
	return fromBuildInfo(debug.ReadBuildInfo())
})

// String returns the build version: a release tag, dev+<revision>[-dirty], or dev.
func String() string { return resolved() }

func fromBuildInfo(info *debug.BuildInfo, ok bool) string {
	if !ok {
		return "dev"
	}
	revision, dirty := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if len(revision) < 7 {
		return "dev"
	}
	v := "dev+" + revision[:7]
	if dirty {
		v += "-dirty"
	}
	return v
}

// UserAgent is sent with every Orchard HTTP request. The console reads the
// collector's version from it, which keeps telemetry bodies unchanged and
// therefore accepted by consoles that predate version reporting.
func UserAgent() string { return "runner-orchard/" + String() }

var agent = regexp.MustCompile(`^runner-orchard/([A-Za-z0-9][A-Za-z0-9.+_-]{0,63})$`)

// FromUserAgent extracts an Orchard version from a User-Agent header, or "".
func FromUserAgent(ua string) string {
	if m := agent.FindStringSubmatch(ua); m != nil {
		return m[1]
	}
	return ""
}
