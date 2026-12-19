package worker

import (
	"path/filepath"
	"strings"
)

// parsePmsetBatt parses the output of `pmset -g batt`. It returns a pointer to
// true for AC power, false for battery or UPS power, and nil if the power
// source line is missing or unrecognised.
func parsePmsetBatt(out string) *bool {
	line := out
	if i := strings.IndexByte(out, '\n'); i >= 0 {
		line = out[:i]
	}
	line = strings.TrimSpace(line)
	const prefix = "Now drawing from '"
	if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, "'") {
		return nil
	}
	src := line[len(prefix) : len(line)-1]
	var v bool
	switch src {
	case "AC Power":
		v = true
	case "Battery Power", "UPS Power":
		v = false
	default:
		return nil
	}
	return &v
}

// parseRunnerWorkers reports whether any line of `ps -axo comm=` output is a
// Runner.Worker executable located under runnerRoot. A worker qualifies when
// its parent directory's parent equals runnerRoot, which covers both
// runnerRoot/bin/ and versioned runnerRoot/bin.<ver>/ layouts.
func parseRunnerWorkers(out, runnerRoot string) bool {
	root := filepath.Clean(runnerRoot)
	for _, line := range strings.Split(out, "\n") {
		p := strings.TrimSpace(line)
		if p == "" {
			continue
		}
		if filepath.Base(p) != "Runner.Worker" {
			continue
		}
		dir := filepath.Dir(p)
		if filepath.Dir(dir) == root {
			return true
		}
	}
	return false
}
