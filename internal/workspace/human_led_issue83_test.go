package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/harness"
)

func TestIssueAndPRPointersResolveActiveTask(t *testing.T) {
	root := t.TempDir()
	runWorkspaceGit(t, root, "init", "-b", "main")
	runWorkspaceGit(t, root, "config", "user.name", "Fixture")
	runWorkspaceGit(t, root, "config", "user.email", "fixture@example.invalid")
	if _, err := harness.InitRepository(harness.InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	outside := "Human instructions 🙂\n"
	for _, file := range []string{"AGENTS.md", "CLAUDE.md"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(outside), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runWorkspaceGit(t, root, "add", ".")
	runWorkspaceGit(t, root, "commit", "-m", "base")
	base := workspaceGitOutput(t, root, "rev-parse", "HEAD")
	wf, err := harness.LoadWorkflow(root, "feature")
	if err != nil {
		t.Fatal(err)
	}
	wu := &contract.WorkUnit{ID: "ISSUE-83", IssueNumber: 83, Title: "Human-led", Objective: "Test pointers"}
	for _, pr := range []bool{false, true} {
		if pr {
			err = CompilePRHarnessBundleAt(root, wu, wf, nil, "developer", contract.GateNone, base, 321)
		} else {
			err = CompileHarnessBundleAt(root, wu, wf, nil, "developer", contract.GateNone, base)
		}
		if err != nil {
			t.Fatal(err)
		}
		status := "swarm issue status 83"
		if pr {
			status = "swarm pr status 321"
		}
		for _, file := range []string{"AGENTS.md", "CLAUDE.md"} {
			raw, err := os.ReadFile(filepath.Join(root, file))
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if !strings.Contains(text, outside) {
				t.Fatal("outside instructions changed", text)
			}
			for _, want := range []string{".swarm/active/WORKUNIT.md", ".swarm/active/SYSTEM_PROMPT.md", status} {
				if !strings.Contains(text, want) {
					t.Fatalf("missing %s in %s: %s", want, file, text)
				}
			}
			if strings.Count(text, ActiveMarkerStart) != 1 || strings.Count(text, ActiveMarkerEnd) != 1 {
				t.Fatalf("stale or missing active pointer in %s: %s", file, text)
			}
		}
	}
}
