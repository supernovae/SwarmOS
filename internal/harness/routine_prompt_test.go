package harness

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// routinePromptCopies returns the repository, embedded template and scaffolded
// copies of a role prompt after checking that all three are identical.
func routinePromptCopies(t *testing.T, role string) map[string]string {
	t.Helper()
	template, err := embeddedTemplates.ReadFile("templates/swarm/prompts/" + role)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := os.ReadFile("../../.swarm/prompts/" + role)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	scaffolded, err := os.ReadFile(filepath.Join(root, ".swarm", "prompts", role))
	if err != nil {
		t.Fatal(err)
	}
	// Normalize line endings so Windows checkouts compare equal.
	normalize := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }
	if !bytes.Equal(normalize(repo), normalize(template)) {
		t.Fatalf(".swarm/prompts/%s differs from internal/harness/templates/swarm/prompts/%s", role, role)
	}
	if !bytes.Equal(normalize(scaffolded), normalize(template)) {
		t.Fatalf("scaffolded .swarm/prompts/%s differs from the embedded template", role)
	}
	return map[string]string{
		"repository": string(normalize(repo)),
		"template":   string(normalize(template)),
		"scaffolded": string(normalize(scaffolded)),
	}
}

func TestRoleOutputContractsAndPromptCopies(t *testing.T) {
	contracts := map[string][]string{
		"planner.md":   {"PLAN.md", "TEST_PLAN.md", "Split recommendation: required", "WorkUnit correction: required", "split_proposal_version: 1"},
		"reviewer.md":  {"REVIEW.md", "VERDICT: APPROVED", "VERDICT: CHANGES_REQUESTED", "swarm:plan-review-findings:start"},
		"developer.md": {"IMPLEMENTATION.md", "Status: PARTIAL"},
		"tester.md":    {"VALIDATION.md", "ACCEPTANCE_EVIDENCE.md", "swarm:acceptance-evidence:start"},
	}
	for role, required := range contracts {
		t.Run(role, func(t *testing.T) {
			prompt := routinePromptCopies(t, role)["scaffolded"]
			for _, want := range required {
				if !strings.Contains(prompt, want) {
					t.Fatalf("role prompt omits output protocol %q", want)
				}
			}
		})
	}
}

func TestCommandPromptCopies(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	commands, err := embeddedTemplates.ReadDir("templates/commands")
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range commands {
		name := command.Name()
		template, err := embeddedTemplates.ReadFile("templates/commands/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, directory := range []string{".claude", ".opencode"} {
			for _, base := range []string{"../..", root} {
				path := filepath.Join(base, directory, "commands", name)
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), template) {
					t.Errorf("%s differs from embedded template", path)
				}
			}
		}
	}
}
