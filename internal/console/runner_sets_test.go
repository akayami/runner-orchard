package console

import (
	"testing"

	"github.com/akayami/runner-orchard/internal/fleet"
)

func TestRunnerSets(t *testing.T) {
	base := Config{Listen: "127.0.0.1:0", AllowedHosts: []string{"localhost"}, PollSeconds: 30}
	valid := []RunnerSet{{Scope: "orgs/example", Prefix: "cluster-a", Platform: "Linux x64", Host: "Example cluster"}}
	c := base
	c.RunnerSets = valid
	if err := c.Validate(); err != nil {
		t.Fatal("valid runner sets rejected:", err)
	}
	for name, sets := range map[string][]RunnerSet{
		"bad scope":      {{Scope: "bad", Prefix: "p", Platform: "x", Host: "y"}},
		"bad prefix":     {{Scope: "orgs/example", Prefix: "../x", Platform: "x", Host: "y"}},
		"bad platform":   {{Scope: "orgs/example", Prefix: "p", Platform: "x\ny", Host: "y"}},
		"bad host":       {{Scope: "orgs/example", Prefix: "p", Platform: "x", Host: ""}},
		"duplicate":      {valid[0], valid[0]},
		"case duplicate": {{Scope: "orgs/example", Prefix: "cluster-a", Platform: "a", Host: "b"}, {Scope: "orgs/EXAMPLE", Prefix: "CLUSTER-A", Platform: "c", Host: "d"}},
	} {
		c := base
		c.RunnerSets = sets
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Display-only application: label-less runners matching scope+prefix get
	// the platform and host; runners with labels are untouched.
	v := fleet.View{Runners: []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "cluster-a-1"},
		{Scope: "orgs/example", ID: 2, Name: "cluster-a-2", Labels: []string{"apple-build"}},
		{Scope: "orgs/other", ID: 3, Name: "cluster-a-3"},
		{Scope: "orgs/example", ID: 4, Name: "builder-1"},
	}}
	applyRunnerSets(&v, valid)
	if v.Runners[0].Platform != "Linux x64" || v.Runners[0].SetHost != "Example cluster" {
		t.Fatal("matching runner not annotated:", v.Runners[0])
	}
	if v.Runners[1].Platform != "" || v.Runners[2].Platform != "" || v.Runners[3].Platform != "" {
		t.Fatal("non-matching runner annotated:", v.Runners)
	}
}
