package harness

import (
	"os"
	"testing"
)

func TestDefaultAgentGuidanceBudget(t *testing.T) {
	rootGuide, err := os.ReadFile("../../AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	scaffold, err := embeddedTemplates.ReadFile("templates/swarm/AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, guide := range []struct {
		name  string
		size  int
		limit int
	}{
		{"SwarmOS AGENTS.md", len(rootGuide), 1024},
		{"scaffold AGENTS.md", len(scaffold), 256},
		{"managed SwarmOS section", len(harnessSection), 256},
	} {
		if guide.size > guide.limit {
			t.Errorf("%s is %d bytes, budget is %d", guide.name, guide.size, guide.limit)
		}
	}
}
