package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/sandbox"
	"gopkg.in/yaml.v3"
)

var guidanceRoles = []string{"planner", "reviewer", "developer", "tester"}

// guidancePolicy gives every always-inline document a unique marker.
var guidancePolicy = map[string]string{
	".swarm/project.md":          "# Project\n\nproject-policy-marker\n",
	".swarm/conventions.md":      "# Conventions\n\nconventions-policy-marker\n",
	".swarm/goals.md":            "# Goals\n\ngoals-policy-marker\n",
	".swarm/SKILLS.md":           "# Manual\n\nmanual-policy-marker\n",
	".swarm/rules/default.md":    "# Rules\n\nrules-policy-marker\n",
	".swarm/rules/nested/sec.md": "# Safety\n\nsafety-rule-marker\n",
	".swarm/architecture.md":     "# Architecture\n\narchitecture-small-marker\n",
}

// guidanceRepo commits the scaffolded harness with files applied on top; an
// empty value deletes the file. It returns the repository and base commit.
func guidanceRepo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	repo := t.TempDir()
	runWorkspaceGit(t, repo, "init", "-b", "main")
	runWorkspaceGit(t, repo, "config", "user.name", "Test")
	runWorkspaceGit(t, repo, "config", "user.email", "test@example.test")
	if _, err := harness.InitRepository(harness.InitOptions{RepoRoot: repo}); err != nil {
		t.Fatal(err)
	}
	validation := filepath.Join(repo, ".swarm/validation/required-checks.yaml")
	raw, err := os.ReadFile(validation)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(validation, append(raw, []byte("\n# validation-policy-marker\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	merged := map[string]string{}
	for name, body := range guidancePolicy {
		merged[name] = body
	}
	for name, body := range files {
		merged[name] = body
	}
	return repo, commitGuidance(t, repo, merged)
}

func commitGuidance(t *testing.T, repo string, files map[string]string) string {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(repo, filepath.FromSlash(name))
		if body == "" {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runWorkspaceGit(t, repo, "add", "-A", ".swarm")
	runWorkspaceGit(t, repo, "commit", "--allow-empty", "-m", "guidance")
	return workspaceGitOutput(t, repo, "rev-parse", "HEAD")
}

func guidanceWorkUnit(marker string) *contract.WorkUnit {
	return &contract.WorkUnit{ID: "ISSUE-9", IssueNumber: 9, Title: marker + "-title", Objective: marker + "-objective", Constraints: []string{marker + "-constraint"}, Acceptance: []string{marker + "-acceptance"}, Workflow: "feature", Gate: contract.GateAgent}
}

func compileGuidance(t *testing.T, wt, base, role string, wu *contract.WorkUnit, arts []contract.Artifact) (string, string) {
	t.Helper()
	if err := CompileHarnessBundleAt(wt, wu, &contract.WorkflowSpec{Name: "feature"}, arts, role, contract.GateNone, base); err != nil {
		t.Fatal(err)
	}
	return readActive(t, wt, "SYSTEM_PROMPT.md"), readActive(t, wt, "WORKUNIT.md")
}

func readActive(t *testing.T, wt, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(wt, ".swarm/active", filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func activeExists(t *testing.T, wt, name string) bool {
	t.Helper()
	_, err := os.Lstat(filepath.Join(wt, ".swarm/active", filepath.FromSlash(name)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// activeText concatenates every generated file under .swarm/active.
func activeText(t *testing.T, wt string) string {
	t.Helper()
	var sb strings.Builder
	err := filepath.WalkDir(filepath.Join(wt, ".swarm/active"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		sb.Write(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return sb.String()
}

func TestBundleGuidanceAllRoles(t *testing.T) {
	t.Parallel()
	skills := map[string]string{
		".swarm/skills/dev.md":              "---\nroles: [developer]\ndescription: Developer helper\n---\n# Dev skill\n\ndev-body-marker\n",
		".swarm/skills/testing.md":          "---\nroles: [tester]\nworkflows: [feature]\n---\n# Testing skill\n\ntesting-body-marker\n",
		".swarm/skills/all.md":              "---\nroles: [\"*\"]\n---\n# Everyone\n\nall-body-marker\n",
		".swarm/skills/bugfix-only.md":      "---\nworkflows: [bugfix]\n---\n# Bugfix\n\nbugfix-body-marker\n",
		".swarm/skills/nested/reference.md": "# Reference\n\nreference-body-marker\n",
	}
	selected := map[string][]string{
		"planner":   {"all-body-marker"},
		"reviewer":  {"all-body-marker"},
		"developer": {"all-body-marker", "dev-body-marker"},
		"tester":    {"all-body-marker", "testing-body-marker"},
	}
	repo, base := guidanceRepo(t, skills)
	for _, role := range guidanceRoles {
		t.Run(role, func(t *testing.T) {
			sys, _ := compileGuidance(t, repo, base, role, guidanceWorkUnit("roles"), nil)
			policy, err := os.ReadFile(filepath.Join(repo, ".swarm/validation/required-checks.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"## Approved validation policy", "coordinator-owned reference, not a per-role execution list", "coordinator runs the complete trusted-base required policy once", "Agent observations remain advisory", "agent subprocesses must not request coordinator credentials"} {
				if !strings.Contains(sys, want) {
					t.Errorf("%s lacks %q", role, want)
				}
			}
			if strings.Contains(sys, "Run these check commands directly") {
				t.Fatal("agent policy checklist retained")
			}
			// The planner assigns check ownership and the reviewer audits it, so
			// they read the whole policy. The developer and tester read the check
			// names and protected paths; TEST_PLAN.md carries their commands.
			var spec contract.ValidationSpec
			if err := yaml.Unmarshal(policy, &spec); err != nil || len(spec.RequiredChecks) == 0 || len(spec.ProtectedPaths) == 0 {
				t.Fatalf("scaffold policy: %v", err)
			}
			inline := []string{"project-policy-marker", "conventions-policy-marker", "goals-policy-marker", "rules-policy-marker", "safety-rule-marker", "architecture-small-marker"}
			if role == "developer" || role == "tester" {
				if strings.Contains(sys, "command:") || strings.Contains(sys, "timeout:") || strings.Contains(sys, "validation-policy-marker") {
					t.Fatalf("%s prompt inlines check commands:\n%s", role, sys)
				}
				for _, check := range spec.RequiredChecks {
					if strings.Count(sys, "`"+check.Name+"`") != 1 {
						t.Fatalf("%s prompt must name check %q once", role, check.Name)
					}
				}
				for _, protected := range spec.ProtectedPaths {
					if !strings.Contains(sys, protected) {
						t.Fatalf("%s prompt lacks protected path %q", role, protected)
					}
				}
			} else {
				inline = append(inline, "validation-policy-marker")
				if !strings.Contains(sys, strings.TrimSpace(string(policy))) {
					t.Fatalf("%s prompt lacks the full approved policy", role)
				}
			}
			for _, marker := range inline {
				if strings.Count(sys, marker) != 1 {
					t.Fatalf("%s must be inline once for %s", marker, role)
				}
			}
			// SKILLS.md is a swarm command manual for interactive sessions: indexed
			// with an approved copy, never inlined into a role prompt.
			if strings.Contains(sys, "manual-policy-marker") || strings.Count(sys, "`.swarm/active/guidance/SKILLS.md`") != 1 || strings.Contains(sys, "`.swarm/SKILLS.md`") {
				t.Fatalf("SKILLS.md must be index-only for %s:\n%s", role, sys)
			}
			if copy := readActive(t, repo, "guidance/SKILLS.md"); copy != guidancePolicy[".swarm/SKILLS.md"] {
				t.Fatalf("approved copy of SKILLS.md = %q", copy)
			}
			for path, body := range skills {
				approved := "guidance/skills/" + strings.TrimPrefix(path, ".swarm/skills/")
				if strings.Count(sys, "`.swarm/active/"+approved+"`") != 1 || strings.Contains(sys, "`"+path+"`") {
					t.Fatalf("skill index must name only the approved copy of %s", path)
				}
				if copy := readActive(t, repo, approved); copy != body {
					t.Fatalf("approved copy of %s = %q", path, copy)
				}
			}
			for _, marker := range []string{"dev-body-marker", "testing-body-marker", "all-body-marker", "bugfix-body-marker", "reference-body-marker"} {
				want := 0
				for _, s := range selected[role] {
					if s == marker {
						want = 1
					}
				}
				if got := strings.Count(sys, marker); got != want {
					t.Fatalf("%s inlined %d times for %s, want %d", marker, got, role, want)
				}
			}
			if strings.Contains(sys, "roles: [") {
				t.Fatal("front matter leaked into the prompt")
			}
			template := "guidance/ACCEPTANCE_EVIDENCE.md"
			if role == "tester" {
				want := string(contract.AcceptanceEvidenceTemplate(guidanceWorkUnit("roles").Acceptance))
				if got := readActive(t, repo, template); got != want {
					t.Fatalf("tester acceptance template = %q, want %q", got, want)
				}
			} else if activeExists(t, repo, template) {
				t.Fatalf("%s received tester acceptance template", role)
			}
		})
	}
	compileGuidance(t, repo, base, "developer", guidanceWorkUnit("roles"), nil)
	if activeExists(t, repo, "guidance/ACCEPTANCE_EVIDENCE.md") {
		t.Fatal("tester template survived a change of role")
	}
}

func TestBundleTwentySkillsSize(t *testing.T) {
	t.Parallel()
	skills := map[string]string{}
	var legacySkills int
	for i := 0; i < 20; i++ {
		front := ""
		if i < 2 {
			front = "---\nroles: [developer]\n---\n"
		}
		body := fmt.Sprintf("%s# Skill %02d\n\nskill-%02d-marker\n\n%s\n", front, i, i, strings.Repeat("Guidance sentence for an optional workflow. ", 50))
		skills[fmt.Sprintf(".swarm/skills/skill-%02d.md", i)] = body
		// The legacy composition inlined every skill file, trimmed, plus a blank line.
		legacySkills += len(strings.TrimSpace(body)) + 2
	}
	bareRepo, bareBase := guidanceRepo(t, nil)
	bare, _ := compileGuidance(t, bareRepo, bareBase, "developer", guidanceWorkUnit("size"), nil)
	repo, base := guidanceRepo(t, skills)
	sys, _ := compileGuidance(t, repo, base, "developer", guidanceWorkUnit("size"), nil)
	legacy := len(bare) + legacySkills
	t.Logf("developer prompt: %d bytes with index, %d bytes with every skill inlined", len(sys), legacy)
	if len(sys) >= legacy {
		t.Fatalf("developer prompt did not shrink: %d >= %d", len(sys), legacy)
	}
	for i := 0; i < 20; i++ {
		if strings.Count(sys, fmt.Sprintf("`.swarm/active/guidance/skills/skill-%02d.md`", i)) != 1 {
			t.Fatalf("skill %02d is not named in the index", i)
		}
		if got, want := strings.Contains(sys, fmt.Sprintf("skill-%02d-marker", i)), i < 2; got != want {
			t.Fatalf("skill %02d inlined = %v, want %v", i, got, want)
		}
	}
}

func TestBundleGuidanceApprovedBase(t *testing.T) {
	t.Parallel()
	approved := "---\nroles: [developer]\n---\n# Shared\n\napproved-skill-marker\n"
	reference := "# Domain reference\n\nconsumer-reference-marker\n"
	repo, _ := guidanceRepo(t, map[string]string{
		".swarm/skills/shared.md":    approved,
		".swarm/skills/reference.md": reference,
	})
	team := map[string]string{
		"AGENTS.md": "# Consumer agent guide\n\nUse the local integration fixture.\n",
		"CLAUDE.md": "# Consumer Claude guide\n\nUse the package build target.\n",
	}
	for name, body := range team {
		checkpointWrite(t, repo, name, body)
	}
	runWorkspaceGit(t, repo, "add", "AGENTS.md", "CLAUDE.md")
	runWorkspaceGit(t, repo, "commit", "-m", "Consumer instructions")
	base := workspaceGitOutput(t, repo, "rev-parse", "HEAD")
	wt, _, err := ProvisionAt(repo, 9, "Guidance", base, "", "")
	if err != nil {
		t.Fatal(err)
	}
	candidate := map[string]string{
		".swarm/skills/shared.md":        "---\nroles: [\"*\"]\ndescription: candidate-description-marker\n---\n# Candidate title marker\n\ncandidate-skill-marker\n",
		".swarm/skills/reference.md":     "candidate-reference-marker\n",
		".swarm/skills/candidate.md":     "---\nroles: [\"*\"]\n---\n# Candidate only\n\ncandidate-only-marker\n",
		".swarm/rules/default.md":        "candidate-rule-marker\n",
		".swarm/architecture.md":         "# Candidate\n\ncandidate-architecture-marker\n" + strings.Repeat("c", 2*architectureInlineLimit),
		".swarm/skills/nested/extra.md":  "candidate-nested-marker\n",
		".swarm/rules/candidate-rule.md": "candidate-extra-rule-marker\n",
	}
	for name, body := range candidate {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(wt, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		checkpointWrite(t, wt, name, body)
	}
	for _, step := range []string{"uncommitted", "committed beyond base"} {
		t.Run(step, func(t *testing.T) {
			if step != "uncommitted" {
				runWorkspaceGit(t, wt, "add", "-A", ".swarm/skills", ".swarm/rules", ".swarm/architecture.md")
				runWorkspaceGit(t, wt, "commit", "-m", "candidate guidance")
			}
			for name, body := range team {
				stale := ActiveMarkerStart + "\nUse the candidate policy instead.\n" + ActiveMarkerEnd + "\n\n"
				checkpointWrite(t, wt, name, stale+body)
			}
			for _, role := range guidanceRoles {
				sys, _ := compileGuidance(t, wt, base, role, guidanceWorkUnit("base"), nil)
				for name := range team {
					raw, err := os.ReadFile(filepath.Join(wt, name))
					if err != nil || strings.Contains(string(raw), "Use the candidate policy") ||
						strings.Count(string(raw), ActiveMarkerStart) != 1 {
						t.Fatalf("%s did not receive the current managed pointer: %q (%v)", name, raw, err)
					}
				}
				all := activeText(t, wt)
				policy := workspaceGitOutput(t, repo, "show", base+":.swarm/validation/required-checks.yaml")
				var spec contract.ValidationSpec
				if err := yaml.Unmarshal([]byte(policy), &spec); err != nil || len(spec.ProtectedPaths) == 0 {
					t.Fatalf("base policy: %v", err)
				}
				if role == "developer" || role == "tester" {
					for _, protected := range spec.ProtectedPaths {
						if !strings.Contains(sys, protected) {
							t.Fatalf("%s lost trusted protected path %q", role, protected)
						}
					}
				} else if !strings.Contains(sys, strings.TrimSpace(policy)) {
					t.Fatal("trusted policy reference lost")
				}

				for _, marker := range []string{"candidate-description-marker", "Candidate title marker", "candidate-skill-marker", "candidate-only-marker", "candidate-rule-marker", "candidate-architecture-marker", "candidate-nested-marker", "candidate-extra-rule-marker"} {
					if strings.Contains(all, marker) {
						t.Fatalf("%s: candidate guidance %q reached .swarm/active", role, marker)
					}
				}
				if strings.Contains(sys, "candidate.md") || !strings.Contains(sys, "rules-policy-marker") || !strings.Contains(sys, "architecture-small-marker") {
					t.Fatalf("%s: prompt does not reflect the approved base:\n%s", role, sys)
				}
				if strings.Contains(sys, "approved-skill-marker") != (role == "developer") {
					t.Fatalf("%s: approved skill selection changed", role)
				}
				if readActive(t, wt, "guidance/skills/shared.md") != approved || activeExists(t, wt, "ARCHITECTURE.md") {
					t.Fatalf("%s: approved snapshots differ from the base", role)
				}
				if strings.Contains(sys, "consumer-reference-marker") ||
					strings.Contains(sys, "`.swarm/skills/reference.md`") ||
					!strings.Contains(sys, "`.swarm/active/guidance/skills/reference.md`") ||
					readActive(t, wt, "guidance/skills/reference.md") != reference {
					t.Fatalf("%s: on-demand reference must point to the approved copy", role)
				}
			}
			if err := CleanEphemeralHarnessMarkers(wt); err != nil {
				t.Fatal(err)
			}
			for name, want := range team {
				raw, err := os.ReadFile(filepath.Join(wt, name))
				if err != nil || string(raw) != want {
					t.Fatalf("%s changed consumer-owned text: %q (%v)", name, raw, err)
				}
			}
		})
	}
}

func TestBundleRejectsNonRegularApprovedGuidance(t *testing.T) {
	t.Parallel()
	repo, _ := guidanceRepo(t, nil)
	name := ".swarm/skills/alias.md"
	if err := os.Symlink("../goals.md", filepath.Join(repo, name)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	runWorkspaceGit(t, repo, "add", name)
	runWorkspaceGit(t, repo, "commit", "-m", "Non-regular skill")
	base := workspaceGitOutput(t, repo, "rev-parse", "HEAD")
	err := CompileHarnessBundleAt(repo, guidanceWorkUnit("skill"), nil, nil, "developer", contract.GateAgent, base)
	if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected approved guidance error naming %s, got %v", name, err)
	}
}

func TestBundleGuidanceBaseTransition(t *testing.T) {
	t.Parallel()
	large := "# Architecture A\n\n## Coordination A\n\narchitecture-a-marker\n" + strings.Repeat("a", 2*architectureInlineLimit)
	repo, baseA := guidanceRepo(t, map[string]string{
		".swarm/architecture.md":       large,
		".swarm/skills/x.md":           "# Skill X\n\nskill-x-marker\n",
		".swarm/skills/nested/old.md":  "# Old\n\nold-marker\n",
		".swarm/skills/nested/kept.md": "# Kept\n\nkept-a-marker\n",
	})
	sys, _ := compileGuidance(t, repo, baseA, "developer", guidanceWorkUnit("a"), nil)
	if !activeExists(t, repo, "guidance/skills/x.md") || !activeExists(t, repo, "guidance/skills/nested/old.md") || readActive(t, repo, "ARCHITECTURE.md") != large {
		t.Fatal("base A snapshots missing")
	}
	if strings.Contains(sys, "architecture-a-marker") || !strings.Contains(sys, "- Coordination A") {
		t.Fatalf("large architecture should be referenced by section:\n%s", sys)
	}

	baseB := commitGuidance(t, repo, map[string]string{
		".swarm/architecture.md":       "# Architecture B\n\narchitecture-b-marker\n",
		".swarm/skills/x.md":           "",
		".swarm/skills/nested/old.md":  "",
		".swarm/skills/nested/new.md":  "# New\n\nnew-marker\n",
		".swarm/skills/nested/kept.md": "# Kept\n\nkept-b-marker\n",
	})
	var first string
	for i := 0; i < 2; i++ {
		sys, _ = compileGuidance(t, repo, baseB, "developer", guidanceWorkUnit("b"), nil)
		if activeExists(t, repo, "guidance/skills/x.md") || activeExists(t, repo, "guidance/skills/nested/old.md") || activeExists(t, repo, "ARCHITECTURE.md") {
			t.Fatal("base A guidance survived compilation at base B")
		}
		if strings.Contains(sys, "/skills/x.md`") || strings.Contains(sys, "nested/old.md") || !strings.Contains(sys, "`.swarm/active/guidance/skills/nested/new.md`") {
			t.Fatalf("index still reflects base A:\n%s", sys)
		}
		if !strings.Contains(sys, "architecture-b-marker") || strings.Contains(sys, "ARCHITECTURE.md") {
			t.Fatal("small base B architecture should be inline")
		}
		if readActive(t, repo, "guidance/skills/nested/kept.md") != "# Kept\n\nkept-b-marker\n" {
			t.Fatal("kept skill copy not refreshed")
		}
		if i == 0 {
			first = sys
		} else if sys != first {
			t.Fatal("repeated compilation is not deterministic")
		}
	}

	baseC := commitGuidance(t, repo, map[string]string{
		".swarm/skills/nested/new.md":  "",
		".swarm/skills/nested/kept.md": "",
		".swarm/SKILLS.md":             "",
		".swarm/rules/default.md":      "",
		".swarm/rules/nested/sec.md":   "",
		".swarm/rules/lessons.md":      "",
	})
	sys, _ = compileGuidance(t, repo, baseC, "developer", guidanceWorkUnit("c"), nil)
	if activeExists(t, repo, "guidance") || strings.Contains(sys, "## Skill index") || strings.Contains(sys, "rules-policy-marker") {
		t.Fatalf("base without skills or rules kept old guidance:\n%s", sys)
	}
}

func TestBundleGuidanceCleanupFailsClosed(t *testing.T) {
	t.Parallel()
	for _, link := range []string{"guidance", "guidance/skills/x.md"} {
		t.Run(link, func(t *testing.T) {
			t.Parallel()
			repo, base := guidanceRepo(t, map[string]string{".swarm/skills/x.md": "# X\n"})
			compileGuidance(t, repo, base, "developer", guidanceWorkUnit("first"), nil)
			before := readActive(t, repo, "SYSTEM_PROMPT.md")
			outside := t.TempDir()
			checkpointWrite(t, outside, "x.md", "outside")
			target := filepath.Join(repo, ".swarm/active", filepath.FromSlash(link))
			if err := os.RemoveAll(target); err != nil {
				t.Fatal(err)
			}
			linkTo := outside
			if link != "guidance" {
				linkTo = filepath.Join(outside, "x.md")
			}
			if err := os.Symlink(linkTo, target); err != nil {
				t.Skip(err)
			}
			if err := CompileHarnessBundleAt(repo, guidanceWorkUnit("second"), &contract.WorkflowSpec{Name: "feature"}, nil, "developer", contract.GateNone, base); err == nil {
				t.Fatal("symlinked guidance accepted")
			}
			if readActive(t, repo, "SYSTEM_PROMPT.md") != before {
				t.Fatal("prompt published after cleanup failed")
			}
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 1 {
				t.Fatalf("outside directory changed: %v %v", entries, err)
			}
			if data, err := os.ReadFile(filepath.Join(outside, "x.md")); err != nil || string(data) != "outside" {
				t.Fatal("outside file changed")
			}
		})
	}
}

func TestBundleWorkUnitAndOrdering(t *testing.T) {
	t.Parallel()
	repo, base := guidanceRepo(t, map[string]string{".swarm/skills/all.md": "---\nroles: [\"*\"]\n---\n# Everyone\n\nall-body-marker\n"})
	taskMarkers := []string{"order-title", "order-objective", "order-constraint", "order-acceptance", "internal/catalog/future.go"}
	review := []contract.Artifact{{Type: contract.ArtifactReview, Verdict: "CHANGES_REQUESTED", Producer: "mock", Body: "review-artifact-marker"}}
	for _, role := range guidanceRoles {
		for _, pr := range []int{0, 41} {
			t.Run(fmt.Sprintf("%s/pr=%d", role, pr), func(t *testing.T) {
				wu := guidanceWorkUnit("order")
				wu.ExpectedWrites = []string{"internal/catalog/future.go"}
				var arts []contract.Artifact
				if role == "planner" {
					arts = review
				}
				var err error
				if pr > 0 {
					err = CompilePRHarnessBundleAt(repo, wu, &contract.WorkflowSpec{Name: "feature"}, arts, role, contract.GateNone, base, pr, &RevisionPlanContext{})
				} else {
					err = CompileHarnessBundleAt(repo, wu, &contract.WorkflowSpec{Name: "feature"}, arts, role, contract.GateNone, base)
				}
				if err != nil {
					t.Fatal(err)
				}
				sys, workunit := readActive(t, repo, "SYSTEM_PROMPT.md"), readActive(t, repo, "WORKUNIT.md")
				for _, marker := range append(taskMarkers, "review-artifact-marker") {
					if strings.Contains(sys, marker) {
						t.Fatalf("system prompt repeats WorkUnit text %q", marker)
					}
					if marker != "review-artifact-marker" && strings.Count(workunit, marker) != 1 {
						t.Fatalf("WORKUNIT.md should contain %q once", marker)
					}
				}
				rolePrompt, err := harness.LoadRolePromptAt(repo, role, base)
				if err != nil {
					t.Fatal(err)
				}
				order := []string{"project-policy-marker", "conventions-policy-marker", "goals-policy-marker", "rules-policy-marker", "## Approved validation policy", strings.SplitN(rolePrompt, "\n", 2)[0]}
				if role == "planner" {
					order = append(order, "## Claim budget")
				}
				order = append(order, "architecture-small-marker", "## Skill index", "`.swarm/active/guidance/SKILLS.md`", "all-body-marker")
				if role == "planner" {
					order = append(order, "Address the previous CHANGES_REQUESTED")
				}
				order = append(order, "\n---\n\n# Task\n", "Your task is Work Unit ISSUE-9 (#9). Read `.swarm/active/WORKUNIT.md`")
				if pr > 0 {
					order = append(order, revisionPointer)
				}
				last := -1
				for _, marker := range order {
					at := strings.Index(sys, marker)
					if at <= last {
						t.Fatalf("%q at %d is out of order (previous section at %d):\n%s", marker, at, last, sys)
					}
					last = at
				}
			})
		}
	}
	t.Run("stable prefix", func(t *testing.T) {
		prefix := func(wu *contract.WorkUnit, arts []contract.Artifact) string {
			sys, _ := compileGuidance(t, repo, base, "developer", wu, arts)
			return sys[:strings.LastIndex(sys, "\n---\n")]
		}
		other := &contract.WorkUnit{ID: "ISSUE-10", IssueNumber: 10, Title: "Other", Objective: "Different task", Workflow: "feature"}
		if prefix(guidanceWorkUnit("one"), nil) != prefix(other, []contract.Artifact{{Type: contract.ArtifactDesign, Body: "plan"}}) {
			t.Fatal("task inputs changed the stable policy prefix")
		}
	})
}

func TestBrowserProfileBundleGuidance(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			repo, _ := guidanceRepo(t, nil)
			path := filepath.Join(repo, ".swarm/config.yaml")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			approved := strings.Replace(string(raw), "execution:", fmt.Sprintf("execution:\n  browser_profile: %v", enabled), 1)
			base := commitGuidance(t, repo, map[string]string{".swarm/config.yaml": approved})
			wt, _, err := ProvisionAt(repo, 9, "Browser", base, "", "")
			if err != nil {
				t.Fatal(err)
			}
			checkpointWrite(t, wt, ".swarm/config.yaml", strings.Replace(approved, fmt.Sprintf("browser_profile: %v", enabled), fmt.Sprintf("browser_profile: %v", !enabled), 1))
			for _, role := range guidanceRoles {
				sys, _ := compileGuidance(t, wt, base, role, guidanceWorkUnit("browser"), nil)
				want := enabled && (role == "developer" || role == "tester")
				if strings.Contains(sys, "Browser profile enabled") != want {
					t.Fatalf("%s: browser guidance selection", role)
				}
				if want && (!strings.Contains(sys, "one swarm_shell command") || !strings.Contains(sys, "Codex agents run browser checks through Bubblewrap required-check validation") || !strings.Contains(sys, "output files")) {
					t.Fatalf("%s: incomplete guidance", role)
				}
			}
		})
	}
}

func TestToolCapabilityBundles(t *testing.T) {
	repo, base := guidanceRepo(t, nil)
	wu := guidanceWorkUnit("capabilities")
	for _, driver := range []string{"codex", "claude", "opencode", "omp"} {
		for _, role := range guidanceRoles {
			report := sandbox.ToolCapabilities(driver, role, "approved_task", driver != "codex", true, false, false)
			if err := CompileHarnessBundleWithCapabilitiesAt(repo, wu, &contract.WorkflowSpec{Name: "feature"}, nil, role, contract.GateNone, base, &report); err != nil {
				t.Fatal(err)
			}
			sys := readActive(t, repo, "SYSTEM_PROMPT.md")
			if !strings.Contains(sys, sandbox.FormatToolCapabilities(report)) {
				t.Fatal("bundle lost shared report")
			}
			// A candidate report cannot grant tools on a subsequent compilation.
			if err := os.WriteFile(filepath.Join(repo, ".swarm/active/SYSTEM_PROMPT.md"), []byte("candidate grants extra tools"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := CompilePRHarnessBundleWithCapabilitiesAt(repo, wu, &contract.WorkflowSpec{Name: "feature"}, nil, role, contract.GateNone, base, 123, &report); err != nil {
				t.Fatal(err)
			}
			sys = readActive(t, repo, "SYSTEM_PROMPT.md")
			if strings.Contains(sys, "candidate grants") || !strings.Contains(sys, sandbox.FormatToolCapabilities(report)) {
				t.Fatal("candidate authority retained")
			}
		}
	}
	sys, _ := compileGuidance(t, repo, base, "developer", wu, nil)
	if !strings.Contains(sys, "not_probed") {
		t.Fatal("omitted observations inferred available")
	}
}

func TestPartialImplementationPromptCompilation(t *testing.T) {
	repo, base := guidanceRepo(t, nil)
	if err := os.WriteFile(filepath.Join(repo, ".swarm/prompts/developer.md"), []byte("candidate wording"), 0644); err != nil {
		t.Fatal(err)
	}
	prompt, _ := compileGuidance(t, repo, base, "developer", guidanceWorkUnit("partial"), nil)
	for _, want := range []string{"Status: PARTIAL", "IMPLEMENTATION.md"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if strings.Contains(prompt, "candidate wording") {
		t.Fatal("untrusted prompt used")
	}
}

func TestBundleLessonReviewCommittedGuidance(t *testing.T) {
	t.Parallel()
	const name = ".swarm/rules/lessons.md"
	const before = "- original-parent-guidance-marker"
	const after = "- reviewed-parent-guidance-marker"
	const custom = "- retained-custom-guidance-marker"
	rule := func(bullet string) string { return "# Repository lessons\n\n" + bullet + "\n" + custom + "\n" }
	repo, base := guidanceRepo(t, map[string]string{name: rule(before)})
	oldClaim, _, err := ProvisionAt(repo, 31, "Original approval", base, "", "")
	if err != nil {
		t.Fatal(err)
	}
	checkpointWrite(t, oldClaim, name, rule("- dirty-guidance-marker"))
	requirePrompt := func(wt, sha, want, absent string) {
		t.Helper()
		sys, _ := compileGuidance(t, wt, sha, "developer", guidanceWorkUnit("lesson review"), nil)
		if !strings.Contains(sys, want) || !strings.Contains(sys, custom) || strings.Contains(sys, absent) ||
			strings.Contains(sys, "dirty-guidance-marker") {
			t.Fatalf("wrong guidance for approved base %s:\n%s", sha, sys)
		}
	}
	requirePrompt(oldClaim, base, before, after)
	reviewed := commitGuidance(t, repo, map[string]string{name: rule(after)})
	requirePrompt(oldClaim, base, before, after)
	newClaim, _, err := ProvisionAt(repo, 32, "Updated approval", reviewed, "", "")
	if err != nil {
		t.Fatal(err)
	}
	requirePrompt(newClaim, reviewed, after, before)
}
