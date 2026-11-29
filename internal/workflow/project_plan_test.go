package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/testutil/gitfixture"
	"gopkg.in/yaml.v3"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/tracker"
)

func setupProjectPlanTestRepo(t *testing.T) (string, *Engine, *tracker.LocalTracker) {
	t.Helper()
	t.Setenv("SWARM_EXECUTION_MODE", "trusted-local")
	root := t.TempDir()
	t.Setenv("SWARM_USER", "maintainer")
	git := func(args ...string) {
		t.Helper()
		if out, err := gitfixture.Command(t, "", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-b", "main")
	git("config", "user.name", "Plan Test")
	git("config", "user.email", "test@example.invalid")
	if _, err := harness.InitRepository(harness.InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "internal", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "api", "handler.go"), []byte("package api\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "initial commit")

	tr := tracker.NewLocalTracker(root)
	eng, err := NewEngine(root, tr)
	if err != nil {
		t.Fatal(err)
	}
	return root, eng, tr
}

func TestProjectPlannerReportsIsolationFailure(t *testing.T) {
	root, engine, _ := setupProjectPlanTestRepo(t)
	t.Setenv("SWARM_EXECUTION_MODE", "")
	entry := engine.Config.Agents["claude"]
	entry.Binary = "swarm-test-missing-claude"
	engine.Config.Agents["claude"] = entry
	source := filepath.Join(root, "roadmap.md")
	if err := os.WriteFile(source, []byte("# Roadmap\n- Deliver a tested feature\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := engine.parseOrSynthesizeRoadmap(t.Context(), root, source, "roadmap.md", "claude", nil, engine.Config)
	if err == nil || !strings.Contains(err.Error(), "is unavailable") {
		t.Fatalf("explicit agent request silently fell back after isolation failure: %v", err)
	}
}

type flakyLinkTracker struct {
	tracker.Tracker
	failChildNum int
	failedOnce   bool
}

func (f *flakyLinkTracker) LinkSubIssue(ctx context.Context, parentNumber, childNumber int) error {
	if childNumber == f.failChildNum && !f.failedOnce {
		f.failedOnce = true
		return os.ErrInvalid
	}
	return f.Tracker.LinkSubIssue(ctx, parentNumber, childNumber)
}

func TestRunProjectPlanFromMarkdownRoadmapAndScanBacklog(t *testing.T) {
	root, eng, tr := setupProjectPlanTestRepo(t)
	ctx := context.Background()

	roadmapPath := filepath.Join(root, "ROADMAP.md")
	roadmap := `# Q4 Roadmap

## Add rate limiter middleware in internal/api/handler.go
### Objective
Implement token-bucket rate limiting for API endpoints in internal/api/handler.go.
### Acceptance Criteria
- [ ] Rate limiter middleware blocks burst traffic
- [ ] Unit tests cover rate limit headers
### Expected Writes
- internal/api/future.go

## Add audit logging to internal/api/handler.go
### Objective
Emit structured audit events from internal/api/handler.go after each request.
### Acceptance Criteria
- [ ] Audit log entries include status code and latency
depends on: 1
### Expected Writes
- internal/api
`
	if err := os.WriteFile(roadmapPath, []byte(roadmap), 0o644); err != nil {
		t.Fatal(err)
	}

	// 0. Preview mode must keep IssueNumber=0, use Step ordinals, and not write to tracker
	preview, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{
		RepoRoot: root,
		FromFile: roadmapPath,
	})
	if err != nil {
		t.Fatalf("RunProjectPlan preview: %v", err)
	}
	if preview.ProposedUnits[0].IssueNumber != 0 || preview.ProposedUnits[1].IssueNumber != 0 {
		t.Fatalf("preview units must keep IssueNumber=0, got %+v", preview.ProposedUnits)
	}
	if !slices.Equal(preview.ProposedUnits[0].ExpectedWrites, []string{"internal/api/future.go"}) ||
		!slices.Equal(preview.WriteOverlaps[1].Issues, []int{2}) || !slices.Equal(preview.WriteOverlaps[2].Issues, []int{1}) {
		t.Fatalf("preview declaration overlap: %+v", preview.WriteOverlaps)
	}
	if !strings.Contains(preview.SummaryMarkdown, "`Step 1`") || !strings.Contains(preview.SummaryMarkdown, "`Step 2`") || strings.Contains(preview.SummaryMarkdown, "`#1`") {
		t.Fatalf("preview markdown should display Step ordinals, not fake #N:\n%s", preview.SummaryMarkdown)
	}
	if all, _ := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"}); len(all) != 0 {
		t.Fatalf("preview must not create tracker issues, got %d", len(all))
	}

	// 1. Decompose roadmap and apply + approve
	fromReport, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{
		RepoRoot: root,
		FromFile: roadmapPath,
		Apply:    true,
		Ready:    true,
	})
	if err != nil {
		t.Fatalf("RunProjectPlan --from --apply: %v", err)
	}
	if fromReport.EpicIssue == nil || !fromReport.EpicCreated || !fromReport.EpicIssue.IsParent() {
		t.Fatalf("expected created Epic issue, got epic=%#v created=%t", fromReport.EpicIssue, fromReport.EpicCreated)
	}
	if len(fromReport.EpicIssue.Labels) != 1 || fromReport.EpicIssue.Type != "" {
		t.Fatalf("expected Epic issue to have no readiness labels, got %v", fromReport.EpicIssue.Labels)
	}
	if !strings.Contains(fromReport.EpicIssue.Body, "# Q4 Roadmap") {
		t.Fatalf("expected Epic body to contain full source file, got:\n%s", fromReport.EpicIssue.Body)
	}
	if len(fromReport.CreatedIssues) != 2 {
		t.Fatalf("expected 2 created child issues, got %d", len(fromReport.CreatedIssues))
	}
	child1 := fromReport.CreatedIssues[0]
	child2 := fromReport.CreatedIssues[1]
	if !slices.Contains(child1.Labels, "swarm:ready") {
		t.Fatalf("expected first child #%d to have swarm:ready, got %v", child1.Number, child1.Labels)
	}
	if len(fromReport.ProposedUnits[1].DependsOn) != 1 || fromReport.ProposedUnits[1].DependsOn[0] != child1.Number {
		t.Fatalf("expected second child #%d to depend on #%d, got %v", child2.Number, child1.Number, fromReport.ProposedUnits[1].DependsOn)
	}
	for i, ch := range fromReport.CreatedIssues {
		wu, err := contract.ParseWorkUnitFromIssue(ch.Number, ch.Title, ch.Body)
		if err != nil || !slices.Equal(wu.ExpectedWrites, preview.ProposedUnits[i].ExpectedWrites) {
			t.Fatalf("published child declaration: %+v, %v", wu, err)
		}
		p, err := tr.ParentIssueNumber(ctx, ch.Number)
		if err != nil || p != fromReport.EpicIssue.Number {
			t.Fatalf("expected child #%d native parent #%d, got (%d, %v)", ch.Number, fromReport.EpicIssue.Number, p, err)
		}
	}

	// 2. Create one unstructured raw issue and one issue touching a protected path
	rawIss, err := tr.CreateIssue(ctx, "Fix panic on empty request body", "When an empty POST body hits internal/api/handler.go it panics.\n- Add nil check and test", []string{"swarm:community"})
	if err != nil {
		t.Fatal(err)
	}
	riskyIss, err := tr.CreateIssue(ctx, "Modify CI workflow", "### Objective\n\nUpdate the validation setup\n\n### Constraints\n\n- Keep fast\n\n### Acceptance Criteria\n\n- [ ] Passes\n\n### Workflow\n\nfeature\n\n### Plan Gate\n\nagent\n\n### Expected Writes\n\n- .github/workflows/swarm-validate.yml\n", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Scan without normalize: Epic (#1) must be skipped, leaving 4 non-Epic open issues
	scanPreview, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{
		RepoRoot: root,
		ScanOpen: true,
	})
	if err != nil {
		t.Fatalf("RunProjectPlan --scan preview: %v", err)
	}
	if len(scanPreview.BacklogItems) != 4 {
		t.Fatalf("expected 4 non-Epic backlog items, got %d", len(scanPreview.BacklogItems))
	}
	var foundRaw, foundRisky bool
	for _, it := range scanPreview.BacklogItems {
		if it.IssueNumber == fromReport.EpicIssue.Number {
			t.Fatalf("scan must skip Epic issue #%d", fromReport.EpicIssue.Number)
		}
		if it.IssueNumber == rawIss.Number {
			foundRaw = true
			if it.ValidWorkUnit || it.RecommendedLabel != "swarm:needs-scope" {
				t.Fatalf("expected raw community issue to be invalid with swarm:needs-scope, got %+v", it)
			}
			if it.WritesKnown || len(it.OverlapsWith) != 0 || !slices.Contains(it.UnknownWith, child1.Number) {
				t.Fatalf("expected the raw issue to have unknown coverage: %+v", it)
			}
		}
		if it.IssueNumber == riskyIss.Number {
			foundRisky = true
			if it.GoalAlignment != "RISK_FLAGGED" || it.RecommendedLabel != "swarm:blocked" {
				t.Fatalf("expected protected-path issue to be RISK_FLAGGED / swarm:blocked, got %+v", it)
			}
		}
	}
	if !foundRaw || !foundRisky {
		t.Fatalf("missing expected backlog items: raw=%t risky=%t", foundRaw, foundRisky)
	}

	// Apply with --normalize: raw issue becomes swarm:draft, Epic remains untouched
	scanApplied, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{
		RepoRoot:  root,
		ScanOpen:  true,
		Apply:     true,
		Normalize: true,
	})
	if err != nil {
		t.Fatalf("RunProjectPlan --scan --apply --normalize: %v", err)
	}
	epicAfterScan, err := tr.GetIssue(ctx, fromReport.EpicIssue.Number)
	if err != nil {
		t.Fatal(err)
	}
	if len(epicAfterScan.Labels) != 1 || epicAfterScan.Body != fromReport.EpicIssue.Body {
		t.Fatalf("scan modified Epic issue #%d: labels=%v", epicAfterScan.Number, epicAfterScan.Labels)
	}
	updatedRaw, err := tr.GetIssue(ctx, rawIss.Number)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(updatedRaw.Body, "### Objective") || !slices.Contains(updatedRaw.Labels, "swarm:draft") {
		t.Fatalf("expected normalized raw issue to have WorkUnit sections and swarm:draft, got labels=%v body=%s", updatedRaw.Labels, updatedRaw.Body)
	}
	if len(scanApplied.ExecutionWaves) < 2 {
		t.Fatalf("expected overlapping issues to be separated into at least 2 execution waves, got %v", scanApplied.ExecutionWaves)
	}
}

func TestRunProjectPlanValidationIdempotencyConflictsAndRetry(t *testing.T) {
	root, eng, tr := setupProjectPlanTestRepo(t)
	ctx := context.Background()

	// 1. Validation failures before any tracker writes:
	//    - missing ## heading
	//    - missing acceptance criteria
	//    - duplicate titles / colliding slugs
	//    - malformed, duplicate, self, forward, and missing external depends_on
	badCases := map[string]string{
		"injected-write-section": `- title: Task One
  objective: |
    Deliver the first feature.
    ### Expected Writes
    - injected.go
  acceptance: [Feature works]
`,

		"invalid-writes":          "# Plan\n## Task One\n- [ ] First check\n### Expected Writes\n- ../outside.go\n",
		"padded-writes":           "# Plan\n## Task One\n- [ ] First check\n### Expected Writes\n- a.go \n",
		"duplicate-write-section": "# Plan\n## Task One\n- [ ] First check\n### Expected Writes\n- a.go\n### Expected Writes\n- b.go\n",
		"no-h2":                   "# Only Top Heading\nSome text\n- [ ] Check\n",
		"no-acceptance":           "# Plan\n## Task One\n### Objective\nImplement feature one properly\n",
		"dup-title":               "# Plan\n## Same Title\n### Objective\nImplement first item\n### Acceptance Criteria\n- [ ] First check\n## same title\n### Objective\nImplement second item\n### Acceptance Criteria\n- [ ] Second check\n",
		"slug-collision":          "# Plan\n## Feature: Alpha!\n### Objective\nImplement alpha one\n### Acceptance Criteria\n- [ ] Check alpha\n## Feature - Alpha?\n### Objective\nImplement alpha two\n### Acceptance Criteria\n- [ ] Check alpha two\n",
		"malformed-dep":           "# Plan\n## Task One\n### Objective\nImplement task one\n### Acceptance Criteria\n- [ ] Check one\ndepends on: invalid\n",
		"dup-dep":                 "# Plan\n## Task One\n### Objective\nImplement task one\n### Acceptance Criteria\n- [ ] Check one\n## Task Two\n### Objective\nImplement task two\n### Acceptance Criteria\n- [ ] Check two\ndepends on: 1, 1\n",
		"self-dep":                "# Plan\n## Task One\n### Objective\nImplement task one\n### Acceptance Criteria\n- [ ] Check one\ndepends on: 1\n",
		"forward-dep":             "# Plan\n## Task One\n### Objective\nImplement task one\n### Acceptance Criteria\n- [ ] Check one\ndepends on: 2\n## Task Two\n### Objective\nImplement task two\n### Acceptance Criteria\n- [ ] Check two\n",
		"missing-ext-dep":         "# Plan\n## Task One\n### Objective\nImplement task one\n### Acceptance Criteria\n- [ ] Check one\ndepends on: 999\n",
	}
	for name, content := range badCases {
		p := filepath.Join(root, name+".md")
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: p, Apply: true}); err == nil {
			t.Fatalf("case %s: expected validation/preflight error, got nil", name)
		}
	}
	if issues, _ := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"}); len(issues) != 0 {
		t.Fatalf("expected 0 issues after validation failures, got %d", len(issues))
	}

	// 2. Outside-repo file: preview succeeds, --apply is rejected before writes
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "OUTSIDE.md")
	singleTaskMD := "# Single Task Plan\n\n## Ship single feature\n### Objective\nDeliver a single well-scoped feature.\n### Acceptance Criteria\n- [ ] Feature test passes\n"
	if err := os.WriteFile(outsideFile, []byte(singleTaskMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: outsideFile, Apply: false}); err != nil {
		t.Fatalf("outside-repo preview should succeed, got %v", err)
	}
	if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: outsideFile, Apply: true}); err == nil {
		t.Fatal("outside-repo --apply must fail")
	}

	// 3. Non-maintainer COLLABORATOR cannot run --from --apply, but can run preview and --scan
	inRepoSingle := filepath.Join(root, "SINGLE.md")
	if err := os.WriteFile(inRepoSingle, []byte(singleTaskMD), 0o644); err != nil {
		t.Fatal(err)
	}
	collabEng, err := NewEngine(root, tr.WithUser("contrib", "COLLABORATOR"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collabEng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: inRepoSingle, Apply: false}); err != nil {
		t.Fatalf("collaborator preview failed: %v", err)
	}
	if _, err := collabEng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: inRepoSingle, Apply: true}); err == nil {
		t.Fatal("collaborator --from --apply must be rejected before writes")
	}
	if _, err := collabEng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, ScanOpen: true}); err != nil {
		t.Fatalf("collaborator --scan failed: %v", err)
	}
	if issues, _ := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"}); len(issues) != 0 {
		t.Fatalf("expected 0 issues after unauthorized --apply, got %d", len(issues))
	}

	// 4. Two independent tasks have NO automatic dependency chaining
	indepPath := filepath.Join(root, "INDEPENDENT.md")
	indepMD := `# Independent Roadmap

## Build alpha command
### Objective
Add alpha CLI command.
### Acceptance Criteria
- [ ] Alpha command runs
### Expected Writes
- internal/cli/future_alpha.go

## Build beta command
### Objective
Add beta CLI command.
### Acceptance Criteria
- [ ] Beta command runs
`
	if err := os.WriteFile(indepPath, []byte(indepMD), 0o644); err != nil {
		t.Fatal(err)
	}
	// Test partial link failure on second child followed by retry
	flakyEng, err := NewEngine(root, &flakyLinkTracker{Tracker: tr, failChildNum: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := flakyEng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: indepPath, Apply: true}); err == nil {
		t.Fatal("expected partial link failure on first attempt")
	}
	// Retry with normal engine: must reuse Epic #1 and Child #2, link already-created Child #3, and create 0 new issues!
	retryReport, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: indepPath, Apply: true})
	if err != nil {
		t.Fatalf("retry RunProjectPlan after partial link failure: %v", err)
	}
	if retryReport.EpicCreated || retryReport.EpicIssue.Number != 1 {
		t.Fatalf("expected retry to reuse Epic #1, got epic=%#v created=%t", retryReport.EpicIssue, retryReport.EpicCreated)
	}
	if len(retryReport.CreatedIssues) != 0 || len(retryReport.ExistingIssues) != 2 {
		t.Fatalf("expected retry to reuse 2 existing children and create 0, got created=%d existing=%d", len(retryReport.CreatedIssues), len(retryReport.ExistingIssues))
	}
	if len(retryReport.ProposedUnits[1].DependsOn) != 0 {
		t.Fatalf("expected independent second task to have empty DependsOn, got %v", retryReport.ProposedUnits[1].DependsOn)
	}
	if p, err := tr.ParentIssueNumber(ctx, 3); err != nil || p != 1 {
		t.Fatalf("expected retry to complete native link for child #3 -> Epic #1, got (%d, %v)", p, err)
	}

	// 5. Repeat apply with no changes (and even when a child is closed) creates no new issues
	//    and --ready on repeat apply does NOT approve reused children
	repeatReport, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: indepPath, Apply: true, Ready: true})
	if err != nil {
		t.Fatalf("repeat apply failed: %v", err)
	}
	if repeatReport.EpicCreated || len(repeatReport.CreatedIssues) != 0 || len(repeatReport.ExistingIssues) != 2 {
		t.Fatalf("unexpected repeat report: %+v", repeatReport)
	}
	reusedChild2, _ := tr.GetIssue(ctx, 2)
	if slices.Contains(reusedChild2.Labels, "swarm:ready") {
		t.Fatalf("--ready on repeat apply must not approve reused child #2: labels=%v", reusedChild2.Labels)
	}

	if err := os.WriteFile(indepPath, []byte(strings.Replace(indepMD, "future_alpha.go", "changed_alpha.go", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: indepPath, Apply: true}); err == nil {
		t.Fatal("changed write declaration reused the published child")
	}

	// 6. Add a 3rd task and remove the 2nd task: Epic body refreshes, 1st task reused, 3rd created, 2nd reported as leftover
	evolvedMD := `# Independent Roadmap

## Build alpha command
### Objective
Add alpha CLI command.
### Acceptance Criteria
- [ ] Alpha command runs
### Expected Writes
- internal/cli/future_alpha.go

## Build gamma command
### Objective
Add gamma CLI command depending on alpha.
### Acceptance Criteria
- [ ] Gamma command runs
depends on: 1
`
	if err := os.WriteFile(indepPath, []byte(evolvedMD), 0o644); err != nil {
		t.Fatal(err)
	}
	evolvedReport, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: indepPath, Apply: true})
	if err != nil {
		t.Fatalf("evolved apply failed: %v", err)
	}
	if evolvedReport.EpicCreated || !strings.Contains(evolvedReport.EpicIssue.Body, "Build gamma command") {
		t.Fatalf("expected Epic #1 body to be refreshed with gamma command, got:\n%s", evolvedReport.EpicIssue.Body)
	}
	if len(evolvedReport.CreatedIssues) != 1 || evolvedReport.CreatedIssues[0].Number != 4 {
		t.Fatalf("expected only gamma (#4) to be created, got %+v", evolvedReport.CreatedIssues)
	}
	if len(evolvedReport.ExistingIssues) != 1 || evolvedReport.ExistingIssues[0].Number != 2 {
		t.Fatalf("expected alpha (#2) to be reused, got %+v", evolvedReport.ExistingIssues)
	}
	if len(evolvedReport.LeftoverIssues) != 1 || evolvedReport.LeftoverIssues[0].Number != 3 || evolvedReport.LeftoverIssues[0].State != "open" {
		t.Fatalf("expected beta (#3) to be reported as open leftover, got %+v", evolvedReport.LeftoverIssues)
	}
	if len(evolvedReport.ProposedUnits[1].DependsOn) != 1 || evolvedReport.ProposedUnits[1].DependsOn[0] != 2 {
		t.Fatalf("expected gamma to depend on reused alpha (#2), got %v", evolvedReport.ProposedUnits[1].DependsOn)
	}

	// 7. Modifying an existing task's acceptance criterion fails preflight with issue number and leaves issue count at 4
	conflictMD := strings.Replace(evolvedMD, "- [ ] Alpha command runs", "- [ ] Alpha command runs with flags", 1)
	if err := os.WriteFile(indepPath, []byte(conflictMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: indepPath, Apply: true}); err == nil || !strings.Contains(err.Error(), "#2") {
		t.Fatalf("expected conflict error mentioning issue #2, got %v", err)
	}
	if all, _ := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"}); len(all) != 4 {
		t.Fatalf("expected issue count to remain 4 after conflict, got %d", len(all))
	}
}

func TestRunProjectPlanClosedReuseAndTrackerEditConflicts(t *testing.T) {
	root, eng, tr := setupProjectPlanTestRepo(t)
	ctx := context.Background()

	planPath := filepath.Join(root, "CLOSED_REUSE.md")
	planMD := `# Closed Reuse Plan

## First closed task
### Objective
Complete the first closed task.
### Acceptance Criteria
- [ ] First closed task verified
`
	if err := os.WriteFile(planPath, []byte(planMD), 0o644); err != nil {
		t.Fatal(err)
	}
	first, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: planPath, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	epicNum := first.EpicIssue.Number
	childNum := first.CreatedIssues[0].Number

	// Mark both Epic and child as closed in local tracker state, then re-run --apply: must reuse both!
	statePath := filepath.Join(root, ".swarm", "local-tracker", "state.json")
	rawBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	closedJSON := strings.ReplaceAll(string(rawBytes), `"state": "open"`, `"state": "closed"`)
	if err := os.WriteFile(statePath, []byte(closedJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	reusedClosed, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: planPath, Apply: true})
	if err != nil {
		t.Fatalf("expected closed Epic and child to be reused, got %v", err)
	}
	if reusedClosed.EpicCreated || reusedClosed.EpicIssue.Number != epicNum || len(reusedClosed.CreatedIssues) != 0 || len(reusedClosed.ExistingIssues) != 1 || reusedClosed.ExistingIssues[0].Number != childNum {
		t.Fatalf("expected closed reuse of epic #%d and child #%d, got %+v", epicNum, childNum, reusedClosed)
	}

	// Foreign title collision: create an unrelated issue whose title matches a new task in the plan
	foreignIss, err := tr.CreateIssue(ctx, "Colliding Task Title", "unrelated manual issue", nil)
	if err != nil {
		t.Fatal(err)
	}
	withCollision := planMD + "\n## colliding task title\n### Objective\nTry to collide with manual issue.\n### Acceptance Criteria\n- [ ] Check\n"
	if err := os.WriteFile(planPath, []byte(withCollision), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: planPath, Apply: true}); err == nil || !strings.Contains(err.Error(), "#3") {
		t.Fatalf("expected foreign title collision mentioning #%d, got %v", foreignIss.Number, err)
	}

	// Restore valid plan, then manually edit child body in tracker -> must reject with child issue number
	if err := os.WriteFile(planPath, []byte(planMD), 0o644); err != nil {
		t.Fatal(err)
	}
	origChild, _ := tr.GetIssue(ctx, childNum)
	if _, err := tr.UpdateIssueBody(ctx, childNum, "tampered body\n"+origChild.Body); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: planPath, Apply: true}); err == nil || !strings.Contains(err.Error(), "#2") {
		t.Fatalf("expected manual child edit conflict mentioning #%d, got %v", childNum, err)
	}
	// Restore child body, then manually edit Epic body in tracker -> must reject with Epic issue number
	_, _ = tr.UpdateIssueBody(ctx, childNum, origChild.Body)
	origEpic, _ := tr.GetIssue(ctx, epicNum)
	_, _ = tr.UpdateIssueBody(ctx, epicNum, "tampered epic\n"+origEpic.Body)
	if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: planPath, Apply: true}); err == nil || !strings.Contains(err.Error(), "#1") {
		t.Fatalf("expected manual Epic edit conflict mentioning #%d, got %v", epicNum, err)
	}
}

func TestProjectPlanExportFormat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ path, want string }{
		{"snapshot.yaml", "yaml"}, {"snapshot.yml", "yaml"}, {"snapshot.JSON", "json"},
		{"snapshot.YaMl", "yaml"}, {"snapshot.YML", "yaml"}, {"snapshot", ""}, {"snapshot.txt", ""}, {"", ""},
	} {
		got, err := ProjectPlanExportFormat(tc.path)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Fatalf("%q: %q, %v", tc.path, got, err)
		}
	}
}

func TestMarshalProjectPlanReport(t *testing.T) {
	t.Parallel()
	report := &ProjectPlanReport{
		Mode: "from-plan", BaseSHA: "abc", PolicyDigest: "policy", GoalsDigest: "goals",
		EpicIssue:      &tracker.Issue{Number: 42, Title: "Release", Labels: []string{}},
		ParentIssue:    &tracker.Issue{Number: 42, Title: "Release", Labels: []string{tracker.ParentLabel}},
		ParentCreated:  true,
		ProposedUnits:  []contract.WorkUnit{{ID: "task", Title: "Unicode café", Objective: "First\nSecond", Constraints: []string{"Keep order"}, Acceptance: []string{"Works"}, DependsOn: []int{3, 1}, Subtasks: []contract.WorkUnit{{ID: "nested", Constraints: []string{}, Acceptance: []string{}}}}},
		BacklogItems:   []IssueSenseItem{{IssueNumber: 7, RecommendedLabel: "swarm:draft", Touchpoints: []string{"b.go", "a.go"}, ExpectedWrites: []string{"future.go"}, WritesKnown: true, UnknownWith: []int{1}}},
		WriteOverlaps:  map[int]TouchpointOverlap{1: {UnknownWith: []int{3}}},
		ExecutionWaves: [][]int{{3, 1}, {7}}, SummaryMarkdown: "# Release\n\nReady.\n",
	}
	before, _ := json.Marshal(report)
	for _, format := range []string{"yaml", "json"} {
		for _, input := range []*ProjectPlanReport{report, {}} {
			data, err := MarshalProjectPlanReport(input, format)
			if err != nil {
				t.Fatal(err)
			}
			again, err := MarshalProjectPlanReport(input, format)
			if err != nil || !bytes.Equal(data, again) {
				t.Fatal("unstable serialization", err)
			}
			if !bytes.HasSuffix(data, []byte("\n")) || bytes.HasSuffix(data, []byte("\n\n")) {
				t.Fatalf("newline: %q", data)
			}
			var decoded ProjectPlanReport
			if format == "json" {
				err = json.Unmarshal(data, &decoded)
			} else {
				err = yaml.Unmarshal(data, &decoded)
			}
			if err != nil || !reflect.DeepEqual(input, &decoded) {
				t.Fatalf("%s roundtrip: %v\n%#v\n%#v", format, err, input, &decoded)
			}
			indent := "  base_sha:"
			if format == "json" {
				indent = "  \"base_sha\":"
			} else {
				indent = "  - id:"
			}
			if input == report && !bytes.Contains(data, []byte(indent)) {
				t.Fatalf("missing indentation %q: %s", indent, data)
			}
		}
	}
	after, _ := json.Marshal(report)
	if !bytes.Equal(before, after) {
		t.Fatal("input changed")
	}
	for _, tc := range []struct {
		r *ProjectPlanReport
		f string
	}{{nil, "yaml"}, {report, "xml"}} {
		if _, err := MarshalProjectPlanReport(tc.r, tc.f); err == nil {
			t.Fatal("expected error")
		}
	}
}

type parentOnlyTracker struct {
	tracker.Tracker
	types int
}

func (p *parentOnlyTracker) CheckIssueType(context.Context, string) error {
	p.types++
	return fmt.Errorf("Epic unavailable; apply without --epic")
}
func (p *parentOnlyTracker) CreateTypedIssue(context.Context, string, string, []string, string) (*tracker.Issue, error) {
	p.types++
	return nil, fmt.Errorf("unexpected typed creation")
}

func TestProjectPlanParentDefaultAndEpicOptIn(t *testing.T) {
	root, _, tr := setupProjectPlanTestRepo(t)
	proxy := &parentOnlyTracker{Tracker: tr}
	eng, err := NewEngine(root, proxy)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "parent-plan.md")
	if err := os.WriteFile(file, []byte("# Roadmap\n\n## Task\n### Objective\nBuild task\n### Acceptance Criteria\n- [ ] Works\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, options := range []ProjectPlanOptions{{Epic: true, FromFile: file}, {Epic: true, ScanOpen: true, Apply: true}} {
		if _, err := eng.RunProjectPlan(ctx, options); err == nil {
			t.Fatal("invalid opt-in accepted")
		}
	}
	if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{FromFile: file, Apply: true, Epic: true}); err == nil {
		t.Fatal("missing type accepted")
	}
	issues, _ := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"})
	if len(issues) != 0 {
		t.Fatal("type failure mutated issues")
	}
	proxy.types = 0
	for n := 0; n < 2; n++ {
		report, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{FromFile: file, Apply: true})
		if err != nil {
			t.Fatal(err)
		}
		if proxy.types != 0 || report.ParentIssue == nil || report.ParentIssue.Type != "" || !report.ParentIssue.IsParent() || report.ParentCreated != (n == 0) || report.ParentIssue.Number != report.EpicIssue.Number {
			t.Fatalf("%+v calls=%d", report, proxy.types)
		}
	}
	// A normal tracker supports typed creation, but cannot retype an existing parent.
	normal, _ := NewEngine(root, tr)
	if _, err := normal.RunProjectPlan(ctx, ProjectPlanOptions{FromFile: file, Apply: true, Epic: true}); err == nil || !strings.Contains(err.Error(), "without --epic") {
		t.Fatalf("mode mismatch: %v", err)
	}
}

func TestProjectPlanEpicOptInAndLegacyReuse(t *testing.T) {
	root, eng, tr := setupProjectPlanTestRepo(t)
	file := filepath.Join(root, "typed-plan.md")
	if err := os.WriteFile(file, []byte("# Typed roadmap\n\n## Task\n### Objective\nBuild task\n### Acceptance Criteria\n- [ ] Works\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	report, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{FromFile: file, Apply: true, Epic: true})
	if err != nil {
		t.Fatal(err)
	}
	if !report.ParentIssue.IsEpic() || !slices.Contains(report.ParentIssue.Labels, tracker.ParentLabel) {
		t.Fatalf("%+v", report.ParentIssue)
	}
	if err := tr.RemoveLabel(ctx, report.ParentIssue.Number, tracker.ParentLabel); err != nil {
		t.Fatal(err)
	}
	proxy := &parentOnlyTracker{Tracker: tr}
	eng, _ = NewEngine(root, proxy)
	reused, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{FromFile: file, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if proxy.types != 0 || reused.ParentCreated || reused.ParentIssue.Number != report.ParentIssue.Number || !reused.ParentIssue.IsEpic() {
		t.Fatalf("%+v calls=%d", reused, proxy.types)
	}
}

// Requests are served in process; every issue-type request is rejected.
type parentPlanTransport func(*http.Request) (*http.Response, error)

func (f parentPlanTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProjectPlanUserRepositoryWithoutIssueTypes(t *testing.T) {
	root, eng, _ := setupProjectPlanTestRepo(t)
	issues := []map[string]any{}
	linked := false
	linkCalls := 0
	client, err := api.NewRESTClient(api.ClientOptions{Host: "github.com", AuthToken: "fixture", Transport: parentPlanTransport(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		respond := func(value any) {
			rec.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(rec).Encode(value); err != nil {
				t.Error(err)
			}
		}
		path := r.URL.Path
		switch {
		case path == "/user":
			respond(map[string]string{"login": "maintainer", "type": "User"})
		case path == "/repos/octo/swarm":
			respond(map[string]any{"owner": map[string]string{"type": "User"}})
		case path == "/repos/octo/swarm/collaborators/maintainer/permission":
			respond(map[string]string{"permission": "maintain"})
		case path == "/repos/octo/swarm/issues" && r.Method == "GET":
			respond(issues)
		case path == "/repos/octo/swarm/issues" && r.Method == "POST":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if _, ok := payload["type"]; ok {
				t.Error("default roadmap sent typed payload")
			}
			labels := []map[string]string{}
			for _, l := range payload["labels"].([]any) {
				labels = append(labels, map[string]string{"name": l.(string)})
			}
			payload["labels"] = labels
			payload["number"] = len(issues) + 1
			payload["id"] = 9000 + len(issues)
			payload["state"] = "open"
			issues = append(issues, payload)
			respond(payload)
		case path == "/repos/octo/swarm/issues/1":
			respond(issues[0])
		case path == "/repos/octo/swarm/issues/2":
			respond(issues[1])
		case path == "/repos/octo/swarm/issues/2/parent":
			if linked {
				respond(issues[0])
			} else {
				http.Error(rec, `{"message":"Not Found"}`, 404)
			}
		case path == "/repos/octo/swarm/issues/1/sub_issues" && r.Method == "POST":
			var payload struct {
				ID int `json:"sub_issue_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if payload.ID != 9001 {
				t.Errorf("native link used %d, want database ID 9001", payload.ID)
			}
			linked = true
			linkCalls++
			respond(issues[1])
		default:
			t.Errorf("forbidden request: %s %s", r.Method, path)
			http.Error(rec, "unexpected endpoint", 500)
		}
		resp := rec.Result()
		resp.Request = r
		return resp, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	tr := tracker.NewGitHubTrackerWithClient("octo", "swarm", client)
	if owner, err := tr.RepositoryOwnerType(context.Background()); err != nil || owner != "User" {
		t.Fatalf("%s %v", owner, err)
	}
	eng.Tracker = tr
	file := filepath.Join(root, "github-parent-plan.md")
	if err := os.WriteFile(file, []byte("# Personal roadmap\n\n## Task\n### Objective\nBuild task\n### Acceptance Criteria\n- [ ] Works\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 2; n++ {
		report, err := eng.RunProjectPlan(context.Background(), ProjectPlanOptions{FromFile: file, Apply: true})
		if err != nil {
			t.Fatal(err)
		}
		if !report.ParentIssue.IsParent() || report.ParentIssue.IsEpic() || report.ParentCreated != (n == 0) {
			t.Fatalf("%+v", report)
		}
	}
	if len(issues) != 2 || !linked || linkCalls != 1 {
		t.Fatalf("issues=%d linked=%t calls=%d", len(issues), linked, linkCalls)
	}
}

func TestProjectPlanParentCannotBeDependencyOrChild(t *testing.T) {
	for _, typed := range []bool{false, true} {
		t.Run(fmt.Sprint(typed), func(t *testing.T) {
			root, eng, tr := setupProjectPlanTestRepo(t)
			ctx := context.Background()
			if _, err := tr.CreateIssue(ctx, "Filler", "", nil); err != nil {
				t.Fatal(err)
			}
			var parent *tracker.Issue
			var err error
			if typed {
				parent, err = tr.CreateTypedIssue(ctx, "External parent", "", nil, "Epic")
			} else {
				parent, err = tr.CreateIssue(ctx, "External parent", "", []string{tracker.ParentLabel})
			}
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(root, "dependency-plan.md")
			body := fmt.Sprintf("# Dependency roadmap\n\n## Task\n### Objective\nBuild task\n### Acceptance Criteria\n- [ ] Works\ndepends on: %d\n", parent.Number)
			if err := os.WriteFile(file, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{FromFile: file, Apply: true}); err == nil || !strings.Contains(err.Error(), "cannot be a WorkUnit dependency") {
				t.Fatalf("%v", err)
			}
			issues, _ := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"})
			if len(issues) != 2 {
				t.Fatal("dependency rejection mutated issues")
			}
			body = strings.Split(body, "depends on:")[0]
			if err := os.WriteFile(file, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			report, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{FromFile: file, Apply: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := tr.AddLabels(ctx, report.CreatedIssues[0].Number, []string{tracker.ParentLabel}); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{FromFile: file, Apply: true}); err == nil || !strings.Contains(err.Error(), "child WorkUnit marker") {
				t.Fatalf("%v", err)
			}
		})
	}
}

func TestRunProjectPlanWriteOverlapCoverage(t *testing.T) {
	root, engine, _ := setupProjectPlanTestRepo(t)
	path := filepath.Join(root, "writes.yaml")
	const roadmap = `
- title: Write alpha
  objective: Consult docs/shared.md
  acceptance: [Alpha works]
  expected_writes: [internal/api/alpha.go]
- title: Write beta
  objective: Consult docs/shared.md
  acceptance: [Beta works]
  expected_writes: [internal/api/beta.go]
- title: Change alpha again
  objective: Consult docs/shared.md
  acceptance: [Alpha changes]
  expected_writes: [internal/api/alpha.go]
- title: Cover the API
  objective: Consult docs/shared.md
  acceptance: [API works]
  expected_writes: [internal/api]
- title: Explore next steps
  objective: Consult docs/shared.md
  acceptance: [Next steps are clear]
- title: Explore migration options
  objective: Consult docs/shared.md
  acceptance: [Migration options are clear]
- title: Write a sibling directory
  objective: Consult docs/shared.md
  acceptance: [Sibling works]
  expected_writes: [internal/api-next/alpha.go]
`
	if err := os.WriteFile(path, []byte(roadmap), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	preview, err := engine.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: path})
	if err != nil {
		t.Fatal(err)
	}
	applied, err := engine.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: path, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	scan, err := engine.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, ScanOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	step := func(i int) int { return i }
	issue := func(i int) int { return applied.ProposedUnits[i-1].IssueNumber }
	for _, surface := range []struct {
		name   string
		key    func(int) int
		lookup func(int) ([]int, []int)
		report *ProjectPlanReport
	}{
		{"preview", step, func(n int) ([]int, []int) { o := preview.WriteOverlaps[n]; return o.Issues, o.UnknownWith }, preview},
		{"apply", issue, func(n int) ([]int, []int) { o := applied.WriteOverlaps[n]; return o.Issues, o.UnknownWith }, applied},
		{"scan", issue, func(n int) ([]int, []int) {
			for _, item := range scan.BacklogItems {
				if item.IssueNumber == n {
					return item.OverlapsWith, item.UnknownWith
				}
			}
			return nil, nil
		}, scan},
	} {
		t.Run(surface.name, func(t *testing.T) {
			keys := func(numbers ...int) []int {
				var result []int
				for _, n := range numbers {
					result = append(result, surface.key(n))
				}
				return result
			}
			for _, row := range []struct {
				step               int
				confirmed, unknown []int
			}{
				{1, keys(3, 4), keys(5, 6)},
				{2, keys(4), keys(5, 6)},
				{4, keys(1, 2, 3), keys(5, 6)},
				{5, nil, keys(1, 2, 3, 4, 6, 7)},
				{7, nil, keys(5, 6)},
			} {
				confirmed, unknown := surface.lookup(surface.key(row.step))
				if !slices.Equal(confirmed, row.confirmed) || !slices.Equal(unknown, row.unknown) {
					t.Fatalf("step %d overlap %v, unknown %v", row.step, confirmed, unknown)
				}
			}
			if len(surface.report.ExecutionWaves) != 3 ||
				!slices.Equal(surface.report.ExecutionWaves[0], keys(1, 2, 5, 6, 7)) ||
				!strings.Contains(surface.report.SummaryMarkdown, "unknown with") {
				t.Fatalf("waves %v\n%s", surface.report.ExecutionWaves, surface.report.SummaryMarkdown)
			}
		})
	}
}

func TestRunProjectPlanRejectsNullExpectedWrites(t *testing.T) {
	const task = "objective: Deliver the catalog feature\nconstraints: []\nacceptance: [Catalog works]\nworkflow: feature\n"
	cases := map[string]string{
		"list.yaml":   "- title: Catalog\n  " + strings.ReplaceAll(task+"expected_writes: null", "\n", "\n  ") + "\n",
		"wrapper.yml": "tasks:\n  - title: Catalog\n    " + strings.ReplaceAll(task+"expected_writes: ~", "\n", "\n    ") + "\n",
		"fenced.md":   "# Roadmap\n## Catalog\n```yaml\n" + task + "expected_writes:\n```\n",
		"escaped.md":  "# Roadmap\n## Catalog\n```yaml\n" + task + `"expected_\x77rites": null` + "\n```\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			root, eng, tr := setupProjectPlanTestRepo(t)
			ctx := context.Background()
			path := filepath.Join(root, name)
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, apply := range []bool{false, true} {
				_, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: path, Apply: apply})
				if err == nil || !strings.Contains(err.Error(), "expected_writes") {
					t.Errorf("apply=%v: expected an expected_writes error, got %v", apply, err)
				}
			}
			issues, err := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"})
			if err != nil || len(issues) != 0 {
				t.Fatalf("expected no tracker issues, got %d (list error: %v)", len(issues), err)
			}
		})
	}
}
