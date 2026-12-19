package worker

import "testing"

func TestParsePmsetBatt(t *testing.T) {
	tru, fls := true, false
	tests := []struct {
		name string
		in   string
		want *bool
	}{
		{"ac", "Now drawing from 'AC Power'\n -InternalBattery-0 (id=123)\t100%; charged\n", &tru},
		{"battery", "Now drawing from 'Battery Power'\n -InternalBattery-0 (id=123)\t80%; discharging\n", &fls},
		{"ups", "Now drawing from 'UPS Power'\n", &fls},
		{"garbage", "hello world\n", nil},
		{"empty", "", nil},
		{"unknown source", "Now drawing from 'Solar'\n", nil},
		{"no quotes", "Now drawing from AC Power\n", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parsePmsetBatt(tc.in)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("got %v, want nil", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("got nil, want %v", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("got %v, want %v", *got, *tc.want)
			}
		})
	}
}

func TestParseRunnerWorkers(t *testing.T) {
	const root = "/Users/x/.local/share/runner-orchard/runner"
	tests := []struct {
		name string
		out  string
		want bool
	}{
		{"under root/bin", root + "/bin/Runner.Worker\n", true},
		{"under root/bin.2.330.0", root + "/bin.2.330.0/Runner.Worker\n", true},
		{"different root", "/Users/x/other/runner/bin/Runner.Worker\n", false},
		{"bak name", root + "/bin/Runner.Worker.bak\n", false},
		{"leading whitespace", "  /usr/bin/bash\n     " + root + "/bin/Runner.Worker\n", true},
		{"empty", "", false},
		{"nested deeper", root + "/a/bin/Runner.Worker\n", false},
		{"only other processes", "/usr/bin/bash\n/bin/ps\n", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRunnerWorkers(tc.out, root); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
