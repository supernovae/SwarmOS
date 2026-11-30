package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/testutil/gitfixture"
	"github.com/supernovae/swarmos/internal/tracker"
	"gopkg.in/yaml.v3"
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

	// Scan without normalize: the Epic appears in the parent section and four issues enter worker triage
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
	if len(scanPreview.ParentRollups) != 1 || scanPreview.ParentRollups[0].IssueNumber != fromReport.EpicIssue.Number ||
		scanPreview.ParentRollups[0].Disposition != parentInProgress || scanPreview.ParentRollups[0].Counts[childReady] != 1 ||
		scanPreview.ParentRollups[0].Counts[childBlocked] != 1 {
		t.Fatalf("unexpected roadmap parent rollup: %+v", scanPreview.ParentRollups)
	}
	var foundRaw, foundRisky bool
	for _, it := range scanPreview.BacklogItems {
		if it.IssueNumber == fromReport.EpicIssue.Number {
			t.Fatalf("worker triage must exclude Epic issue #%d", fromReport.EpicIssue.Number)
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
  expected_writes: []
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

func TestRunProjectPlanRejectsNullExpectedWrites(t *testing.T) {
	cases := []struct {
		name, content, wantError string
	}{
		{"bare.yaml", "- title: Task One\n  objective: Deliver a feature\n  acceptance: [Feature works]\n  expected_writes: null\n", "expected_writes must be a list, got null"},
		{"wrapped.yaml", "tasks:\n  - title: Task One\n    objective: Deliver a feature\n    acceptance: [Feature works]\n    expected_writes: ~\n", "expected_writes must be a list, got null"},
		{"fenced.md", "# Plan\n## Task One\n```yaml\nobjective: Deliver a feature\nacceptance: [Feature works]\nexpected_writes:\n```\n- [ ] Feature works\n", "expected_writes must be a list, got null"},
		{"escaped.md", "# Plan\n## Task One\n```yaml\nobjective: Deliver a feature\nconstraints: []\nacceptance: [Feature works]\nworkflow: feature\n" + `"expected_\x77rites": null` + "\n```\n", "expected_writes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, eng, tr := setupProjectPlanTestRepo(t)
			ctx := t.Context()
			path := filepath.Join(root, tc.name)
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, apply := range []bool{false, true} {
				_, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, FromFile: path, Apply: apply})
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Errorf("apply=%v: expected %q error, got %v", apply, tc.wantError, err)
				}
			}
			issues, err := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"})
			if err != nil || len(issues) != 0 {
				t.Fatalf("expected no tracker issues, got %d (list error: %v)", len(issues), err)
			}
		})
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
	manager := lease.NewManager(tr, eng.Config.Security)
	manager.SetStore(root, coordination.NewFileStore(root))
	eng.LeaseManager = manager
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

type rollupTestStore struct {
	coordination.Store
	testing   *testing.T
	loads     []int
	failChild int
	readError error
}

func (s *rollupTestStore) Load(ctx context.Context, n int) ([]byte, string, error) {
	s.loads = append(s.loads, n)
	if n == s.failChild {
		return nil, "", s.readError
	}
	return s.Store.Load(ctx, n)
}

func (s *rollupTestStore) CompareAndSwap(context.Context, int, string, []byte) (string, error) {
	s.testing.Fatal("backlog rollup or triage unexpectedly wrote coordinator state")
	return "", nil
}

type rollupTestTracker struct {
	tracker.Tracker
	testing      *testing.T
	parent       int
	preview      bool
	listingError error
	listFailed   bool
	commentIssue int
	commentBody  string
}

func (s *rollupTestTracker) ListSubIssues(ctx context.Context, n int) ([]*tracker.Issue, error) {
	if n == s.parent && s.listingError != nil {
		s.listFailed = true
		return nil, s.listingError
	}
	return s.Tracker.ListSubIssues(ctx, n)
}

func (s *rollupTestTracker) CreateComment(ctx context.Context, n int, body string) (*tracker.Comment, error) {
	s.checkWrite(n)
	s.commentIssue, s.commentBody = n, body
	return s.Tracker.CreateComment(ctx, n, body)
}

func (s *rollupTestTracker) checkWrite(n int) {
	s.testing.Helper()
	if s.preview || n == s.parent {
		s.testing.Fatalf("unexpected tracker write to #%d (preview=%t)", n, s.preview)
	}
}

func (s *rollupTestTracker) AddLabels(ctx context.Context, n int, labels []string) error {
	s.checkWrite(n)
	return s.Tracker.AddLabels(ctx, n, labels)
}

func (s *rollupTestTracker) RemoveLabel(ctx context.Context, n int, label string) error {
	s.checkWrite(n)
	return s.Tracker.RemoveLabel(ctx, n, label)
}

func (s *rollupTestTracker) UpdateIssueBody(ctx context.Context, n int, body string) (*tracker.Issue, error) {
	s.checkWrite(n)
	return s.Tracker.UpdateIssueBody(ctx, n, body)
}

func (s *rollupTestTracker) CloseIssueCompleted(ctx context.Context, n int) error {
	s.checkWrite(n)
	closer := s.Tracker.(interface {
		CloseIssueCompleted(context.Context, int) error
	})
	return closer.CloseIssueCompleted(ctx, n)
}

func rollupFixtureIssue(t *testing.T, tr *tracker.LocalTracker, parent int, labels ...string) *tracker.Issue {
	t.Helper()
	issue, err := tr.CreateIssue(t.Context(), "Fixture child or parent", "A fixture report", labels)
	if err != nil {
		t.Fatal(err)
	}
	if parent != 0 {
		if err := tr.LinkSubIssue(t.Context(), parent, issue.Number); err != nil {
			t.Fatal(err)
		}
	}
	return issue
}

func rollupJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func seedRollupCoordinator(t *testing.T, root string, n int, state lease.IssueState) {
	t.Helper()
	state.Lease.IssueNumber = n
	if _, err := coordination.NewFileStore(root).CompareAndSwap(t.Context(), n, "", rollupJSON(t, state)); err != nil {
		t.Fatal(err)
	}
}

const rollupHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func rollupSubmission(pr int, address string) lease.IssueState {
	return lease.IssueState{PRNumber: pr, PRURL: address, Branch: "feature", BaseBranch: "main", SubmittedHeadSHA: rollupHead}
}

func editRollupLocalState(t *testing.T, root string, edit func(map[string]json.RawMessage)) {
	t.Helper()
	path := filepath.Join(root, ".swarm", "local-tracker", "state.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	edit(state)
	if err := os.WriteFile(path, rollupJSON(t, state), 0600); err != nil {
		t.Fatal(err)
	}
}

func readRollupJSONMap[T any](t *testing.T, raw []byte) map[int]*T {
	t.Helper()
	var rows map[int]*T
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func scanRollup(t *testing.T, eng *Engine, opts ProjectPlanOptions) *ProjectPlanReport {
	t.Helper()
	opts.ScanOpen = true
	report, err := eng.RunProjectPlan(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func assertRollup(t *testing.T, report *ProjectPlanReport, parent int, disposition parentDisposition, complete bool, statuses ...parentChildStatus) parentRollup {
	t.Helper()
	pos := slices.IndexFunc(report.ParentRollups, func(p parentRollup) bool { return p.IssueNumber == parent })
	if pos < 0 {
		t.Fatalf("missing parent #%d: %+v", parent, report.ParentRollups)
	}
	p := report.ParentRollups[pos]
	expectedCounts := make(parentChildCounts)
	for _, status := range parentChildStatuses {
		expectedCounts[status] = 0
	}
	for _, status := range statuses {
		expectedCounts[status]++
	}
	if p.Disposition != disposition || p.Complete != complete || len(p.Children) != len(statuses) || !reflect.DeepEqual(expectedCounts, p.Counts) {
		t.Fatalf("parent #%d: got %+v, want %s, complete=%t, counts %v", parent, p, disposition, complete, expectedCounts)
	}
	for i, status := range statuses {
		if p.Children[i].Status != status {
			t.Fatalf("child %d: got %+v, want %s", i, p.Children[i], status)
		}
	}
	data, err := MarshalProjectPlanReport(report, "json")
	if err != nil {
		t.Fatal(err)
	}
	var decoded ProjectPlanReport
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.ParentRollups, report.ParentRollups) {
		t.Fatalf("JSON parent rollups changed: %s", data)
	}
	var counts []string
	for _, status := range parentChildStatuses {
		counts = append(counts, fmt.Sprintf("%d %s", expectedCounts[status], status))
	}
	label := "Children"
	if !complete {
		label = "Observed children (incomplete)"
	}
	lines := fmt.Sprintf("— %s**\n  - %s (%d) · %s", disposition, label, len(statuses), strings.Join(counts, ", "))
	if !strings.Contains(report.SummaryMarkdown, lines) {
		t.Fatalf("missing %q in Markdown:\n%s", lines, report.SummaryMarkdown)
	}
	return p
}

func TestProjectPlanParentRollup(t *testing.T) {
	t.Run("local outcomes", func(t *testing.T) {
		root, eng, tr := setupProjectPlanTestRepo(t)
		delivered := rollupFixtureIssue(t, tr, 0, tracker.ParentLabel)
		deciding := rollupFixtureIssue(t, tr, 0, tracker.ParentLabel)
		ongoing := rollupFixtureIssue(t, tr, 0, tracker.ParentLabel)
		empty := rollupFixtureIssue(t, tr, 0, tracker.ParentLabel)
		merged := rollupFixtureIssue(t, tr, delivered.Number)
		canceled := rollupFixtureIssue(t, tr, deciding.Number)
		noPR := rollupFixtureIssue(t, tr, deciding.Number)
		closedPR := rollupFixtureIssue(t, tr, deciding.Number)
		nested := rollupFixtureIssue(t, tr, deciding.Number, tracker.ParentLabel)
		rollupFixtureIssue(t, tr, ongoing.Number, "swarm:draft")
		rollupFixtureIssue(t, tr, ongoing.Number, "swarm:blocked")
		active := rollupFixtureIssue(t, tr, ongoing.Number)
		now := time.Now()
		seedRollupCoordinator(t, root, active.Number, lease.IssueState{Lease: contract.Lease{Status: "active", ExpiresAt: now.Add(time.Hour)}})
		prs := make(map[int]*tracker.PullRequest)
		for _, entry := range []struct {
			issue  *tracker.Issue
			number int
			merged bool
		}{{merged, 11, true}, {canceled, 12, true}, {closedPR, 13, false}} {
			address := fmt.Sprintf("local://pulls/%d", entry.number)
			seedRollupCoordinator(t, root, entry.issue.Number, rollupSubmission(entry.number, address))
			pr := &tracker.PullRequest{Number: entry.number, IssueNumber: entry.issue.Number, HTMLURL: address, Head: "feature", HeadSHA: rollupHead, Base: "main", State: "closed", Merged: entry.merged}
			if entry.merged {
				pr.MergedAt, pr.MergeCommitSHA = &now, strings.Repeat("b", 40)
			}
			prs[entry.number] = pr
		}
		editRollupLocalState(t, root, func(state map[string]json.RawMessage) {
			issues := readRollupJSONMap[tracker.Issue](t, state["issues"])
			for _, issue := range []*tracker.Issue{merged, canceled, noPR, closedPR} {
				issues[issue.Number].State, issues[issue.Number].StateReason = "closed", "completed"
			}
			issues[canceled.Number].StateReason = "not_planned"
			state["issues"], state["pull_requests"] = rollupJSON(t, issues), rollupJSON(t, prs)
		})
		report := scanRollup(t, eng, ProjectPlanOptions{Now: now})
		done := assertRollup(t, report, delivered.Number, parentClosureReview, true, childMerged)
		child := done.Children[0]
		if done.IssueURL != "" || child.IssueURL != "" || child.PRURL != "" || child.PRNumber != 11 ||
			!strings.Contains(report.SummaryMarkdown, fmt.Sprintf("#%d · merged · PR #11", merged.Number)) {
			t.Fatalf("local evidence: %+v", done)
		}
		needs := assertRollup(t, report, deciding.Number, parentOwnerDecision, true, childCanceled, childUnknown, childClosedUnmerged, childUnknown)
		if needs.Children[0].PRNumber != 0 || needs.Children[1].Reason != rollupNoDelivery ||
			needs.Children[2].Reason != rollupClosedPR || needs.Children[3].IssueNumber != nested.Number {
			t.Fatalf("owner decisions: %+v", needs)
		}
		assertRollup(t, report, ongoing.Number, parentInProgress, true, childDraft, childBlocked, childActive)
		noChildren := assertRollup(t, report, empty.Number, parentOwnerDecision, true)
		if !slices.Equal(noChildren.Reasons, []parentRollupReason{rollupNoChildren}) {
			t.Fatalf("empty parent: %+v", noChildren)
		}
	})
	for _, tc := range []struct {
		name        string
		urls        []string
		host        string
		statuses    []parentChildStatus
		reason      parentRollupReason
		disposition parentDisposition
		scenario    string
	}{
		{name: "foreign collision", urls: []string{"https://github.com/other/project/issues/42"}, statuses: []parentChildStatus{childUnknown}, reason: rollupForeignChild, disposition: parentOwnerDecision},
		{name: "same repository", urls: []string{"https://github.com/octo/swarm/issues/42"}, statuses: []parentChildStatus{childMerged}, disposition: parentClosureReview},
		{name: "both repositories", urls: []string{"https://github.com/other/project/issues/42", "https://github.com/octo/swarm/issues/42"}, statuses: []parentChildStatus{childUnknown, childMerged}, reason: rollupForeignChild, disposition: parentOwnerDecision},
		{name: "missing URL", urls: []string{""}, statuses: []parentChildStatus{childUnknown}, reason: rollupUnverifiedRepo, disposition: parentOwnerDecision},
		{name: "malformed URL", urls: []string{"https://github.com/octo/swarm/issues/%34%32"}, statuses: []parentChildStatus{childUnknown}, reason: rollupUnverifiedRepo, disposition: parentOwnerDecision},
		{name: "wrong host", urls: []string{"https://other.example/octo/swarm/issues/42"}, statuses: []parentChildStatus{childUnknown}, reason: rollupUnverifiedRepo, disposition: parentOwnerDecision},
		{name: "case-insensitive slug", urls: []string{"https://github.com/OCTO/SwArM/issues/42"}, statuses: []parentChildStatus{childMerged}, disposition: parentClosureReview},
		{name: "configured host", host: "github.example", urls: []string{"https://github.example/octo/swarm/issues/42"}, statuses: []parentChildStatus{childMerged}, disposition: parentClosureReview},
		{name: "mismatched PR", urls: []string{"https://github.com/octo/swarm/issues/42"}, statuses: []parentChildStatus{childUnknown}, reason: rollupPRFailed, disposition: parentOwnerDecision, scenario: "identity"},
		{name: "failed PR read", urls: []string{"https://github.com/octo/swarm/issues/42"}, statuses: []parentChildStatus{childUnknown}, reason: rollupPRFailed, disposition: parentOwnerDecision, scenario: "read"},
		{name: "advanced final head", urls: []string{"https://github.com/octo/swarm/issues/42"}, statuses: []parentChildStatus{childUnknown}, reason: rollupPRFailed, disposition: parentOwnerDecision, scenario: "head"},
		{name: "canceled with recorded PR", urls: []string{"https://github.com/octo/swarm/issues/42"}, statuses: []parentChildStatus{childCanceled}, reason: rollupCanceled, disposition: parentOwnerDecision, scenario: "canceled"},
		{name: "closed with no PR", urls: []string{"https://github.com/octo/swarm/issues/42"}, statuses: []parentChildStatus{childUnknown}, reason: rollupNoDelivery, disposition: parentOwnerDecision, scenario: "no-pr"},
		{name: "closed without merge", urls: []string{"https://github.com/octo/swarm/issues/42"}, statuses: []parentChildStatus{childClosedUnmerged}, reason: rollupClosedPR, disposition: parentOwnerDecision, scenario: "closed-pr"},
		{name: "active open PR", urls: []string{"https://github.com/octo/swarm/issues/42"}, statuses: []parentChildStatus{childActive}, disposition: parentInProgress, scenario: "open-pr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := tc.host
			if host == "" {
				host = "github.com"
			}
			repoURL := "https://" + host + "/octo/swarm"
			prURL := repoURL + "/pull/55"
			rows := make([]map[string]any, 0, len(tc.urls))
			state, stateReason := "closed", "completed"
			switch tc.scenario {
			case "open-pr":
				state, stateReason = "open", ""
			case "canceled":
				stateReason = "not_planned"
			}
			for _, address := range tc.urls {
				rows = append(rows, map[string]any{"number": 42, "html_url": address, "state": state, "state_reason": stateReason})
			}
			prReads := 0
			eng, root, store := githubRollupFixture(t, host, func(r *http.Request, rec *httptest.ResponseRecorder) any {
				switch {
				case strings.HasSuffix(r.URL.Path, "/issues/23/sub_issues"):
					return rows
				case strings.HasSuffix(r.URL.Path, "/pulls/55"):
					prReads++
					if tc.scenario == "read" {
						rec.WriteHeader(http.StatusServiceUnavailable)
						return map[string]string{"message": "fixture read failure"}
					}
					number, head := 55, rollupHead
					if tc.scenario == "identity" {
						number = 56
					}
					if tc.scenario == "head" {
						head = strings.Repeat("c", 40)
					}
					repo := map[string]string{"full_name": "octo/swarm"}
					pr := map[string]any{"number": number, "html_url": prURL, "state": "closed",
						"head": map[string]any{"ref": "feature", "sha": head, "repo": repo},
						"base": map[string]any{"ref": "main", "repo": repo}}
					switch tc.scenario {
					case "open-pr":
						pr["state"] = "open"
					case "closed-pr":
					default:
						pr["merged"] = true
						pr["merge_commit_sha"] = strings.Repeat("b", 40)
						pr["merged_at"] = "2026-05-01T13:00:00Z"
					}
					return pr
				case strings.HasSuffix(r.URL.Path, "/git/ref/heads/main") && tc.scenario == "open-pr":
					return map[string]any{"object": map[string]string{"sha": strings.Repeat("d", 40)}}
				default:
					t.Fatalf("unexpected local issue or PR lookup: %s", r.URL.Path)
					return nil
				}
			})
			if tc.scenario != "no-pr" {
				seedRollupCoordinator(t, root, 42, rollupSubmission(55, prURL))
			}
			report := scanRollup(t, eng, ProjectPlanOptions{})
			incomplete := tc.reason == rollupForeignChild || tc.reason == rollupUnverifiedRepo || tc.reason == rollupPRFailed
			p := assertRollup(t, report, 23, tc.disposition, !incomplete, tc.statuses...)
			if p.IssueURL != repoURL+"/issues/23" || !strings.Contains(report.SummaryMarkdown, p.IssueURL) {
				t.Fatalf("missing parent issue link: %+v", p)
			}
			hasPREvidence := slices.Contains(tc.statuses, childMerged) || tc.scenario == "open-pr" || tc.scenario == "closed-pr"
			wantPRRead := hasPREvidence || tc.reason == rollupPRFailed
			wantStateRead := wantPRRead || tc.scenario == "no-pr"
			if (prReads != 0) != wantPRRead || slices.Contains(store.loads, 42) != wantStateRead {
				t.Fatalf("PR reads %d, coordination reads %v, wanted PR read=%t, state read=%t", prReads, store.loads, wantPRRead, wantStateRead)
			}
			for i, child := range p.Children {
				if child.Status == childMerged || child.Status == childActive || child.Status == childClosedUnmerged {
					if child.PRNumber != 55 || child.PRURL != prURL || child.IssueURL != tc.urls[i] ||
						!strings.Contains(report.SummaryMarkdown, child.IssueURL) || !strings.Contains(report.SummaryMarkdown, prURL) {
						t.Fatalf("missing PR evidence: %+v", child)
					}
				} else if child.Reason != tc.reason || child.PRNumber != 0 || child.PRURL != "" {
					t.Fatalf("unexpected unresolved child: %+v", child)
				}
				if child.Reason == rollupForeignChild || child.Reason == rollupUnverifiedRepo {
					if child.IssueURL != "" || !strings.Contains(report.SummaryMarkdown, fmt.Sprintf("#42 · unknown · %s", tc.reason)) {
						t.Fatalf("unexpected unresolved reference: %+v", child)
					}
				}
			}
			if !hasPREvidence && strings.Contains(report.SummaryMarkdown, "PR #55") {
				t.Fatal("unverified PR was exposed in Markdown")
			}
		})
	}
}

func githubRollupFixture(t *testing.T, host string, handle func(*http.Request, *httptest.ResponseRecorder) any) (*Engine, string, *rollupTestStore) {
	t.Helper()
	root, localEngine, _ := setupProjectPlanTestRepo(t)
	repoURL := "https://" + host + "/octo/swarm"
	client, err := api.NewRESTClient(api.ClientOptions{Host: host, AuthToken: "fixture", Transport: parentPlanTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatalf("preview wrote to GitHub: %s %s", r.Method, r.URL.Path)
		}
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		var data any
		switch {
		case strings.HasSuffix(r.URL.Path, "/repos/octo/swarm/issues"):
			data = []map[string]any{{"number": 23, "html_url": repoURL + "/issues/23", "state": "open", "labels": []map[string]string{{"name": tracker.ParentLabel}}}}
		case strings.HasSuffix(r.URL.Path, "/repos/octo/swarm/pulls"):
			data = []any{}
		default:
			data = handle(r, rec)
		}
		if err := json.NewEncoder(rec).Encode(data); err != nil {
			t.Fatal(err)
		}
		resp := rec.Result()
		resp.Request = r
		return resp, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	gh := tracker.NewGitHubTrackerWithClient("octo", "swarm", client)
	manager := lease.NewManager(gh, localEngine.Config.Security)
	store := &rollupTestStore{Store: coordination.NewFileStore(root), testing: t}
	manager.SetStore(root, store)
	return NewEngineWithManager(root, gh, manager, localEngine.Config, false, ""), root, store
}

func TestProjectPlanParentRollupIncomplete(t *testing.T) {
	const path = "/home/swarm-rollup-sentinel/private/checkout"
	const host = "rollup-sentinel.internal.invalid"
	privateErr := fmt.Errorf("backend failure: %w", fmt.Errorf("read %s through %s", path, host))
	for _, reason := range []parentRollupReason{rollupListFailed, rollupStateFailed} {
		t.Run(string(reason), func(t *testing.T) {
			root, eng, tr := setupProjectPlanTestRepo(t)
			parent := rollupFixtureIssue(t, tr, 0, tracker.ParentLabel)
			issue := rollupFixtureIssue(t, tr, parent.Number)
			tracking := rollupFixtureIssue(t, tr, 0)
			if err := tr.CloseIssueCompleted(t.Context(), issue.Number); err != nil {
				t.Fatal(err)
			}
			spy := &rollupTestTracker{Tracker: tr, testing: t, parent: parent.Number}
			store := &rollupTestStore{Store: coordination.NewFileStore(root), testing: t}
			eng.Tracker = spy
			eng.LeaseManager.SetStore(root, store)
			var statuses []parentChildStatus
			if reason == rollupListFailed {
				spy.listingError = privateErr
			} else {
				store.failChild, store.readError = issue.Number, privateErr
				statuses = []parentChildStatus{childUnknown}
			}
			report := scanRollup(t, eng, ProjectPlanOptions{Apply: true, PublishIssue: tracking.Number})
			p := assertRollup(t, report, parent.Number, parentOwnerDecision, false, statuses...)
			if !slices.Equal(p.Reasons, []parentRollupReason{reason}) || spy.commentIssue != tracking.Number {
				t.Fatalf("missing reason or publication: rollup %+v, comment issue %d", p, spy.commentIssue)
			}
			if reason == rollupListFailed && !spy.listFailed {
				t.Fatal("did not exercise listing failure")
			}
			if reason == rollupStateFailed && (!slices.Contains(store.loads, issue.Number) || p.Children[0].Reason != reason) {
				t.Fatalf("did not exercise and report state failure: %+v, loads %v", p, store.loads)
			}
			data, err := MarshalProjectPlanReport(report, "json")
			if err != nil {
				t.Fatal(err)
			}
			for _, output := range []string{report.SummaryMarkdown, string(data), spy.commentBody} {
				if strings.Contains(output, path) || strings.Contains(output, host) || !strings.Contains(output, string(reason)) ||
					!strings.Contains(output, fmt.Sprintf("#%d — Owner decision", parent.Number)) || strings.Contains(output, string(parentClosureReview)) {
					t.Fatalf("unexpected reason or publication output: %s", output)
				}
				if reason == rollupStateFailed && !strings.Contains(output, fmt.Sprintf("#%d · unknown · %s", issue.Number, reason)) {
					t.Fatalf("missing child reason context: %s", output)
				}
			}
		})
	}
	for _, tc := range []struct {
		name       string
		childOrder []int
		reason     parentRollupReason
	}{
		{"local partial read", []int{3, 999}, rollupListFailed},
		{"duplicate and self-link", []int{3, 3, 1}, rollupInvalidChild},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, eng, tr := setupProjectPlanTestRepo(t)
			parent := rollupFixtureIssue(t, tr, 0, tracker.ParentLabel)
			healthy := rollupFixtureIssue(t, tr, 0, tracker.ParentLabel)
			child := rollupFixtureIssue(t, tr, parent.Number)
			rollupFixtureIssue(t, tr, healthy.Number)
			now := time.Now()
			address := "local://pulls/55"
			seedRollupCoordinator(t, root, child.Number, rollupSubmission(55, address))
			editRollupLocalState(t, root, func(state map[string]json.RawMessage) {
				issues := readRollupJSONMap[tracker.Issue](t, state["issues"])
				issues[child.Number].State = "closed"
				state["issues"] = rollupJSON(t, issues)
				state["child_order"] = rollupJSON(t, map[int][]int{parent.Number: tc.childOrder})
				state["pull_requests"] = rollupJSON(t, map[int]*tracker.PullRequest{55: {
					Number: 55, IssueNumber: child.Number, HTMLURL: address, Head: "feature", HeadSHA: rollupHead, Base: "main", State: "closed",
					Merged: true, MergedAt: &now, MergeCommitSHA: strings.Repeat("b", 40),
				}})
			})
			report := scanRollup(t, eng, ProjectPlanOptions{})
			p := assertRollup(t, report, parent.Number, parentOwnerDecision, false, childMerged)
			if !slices.Equal(p.Reasons, []parentRollupReason{tc.reason}) {
				t.Fatalf("unexpected incomplete reasons: %+v", p)
			}
			assertRollup(t, report, healthy.Number, parentInProgress, true, childDraft)
			if report.ParentRollups[0].IssueNumber != parent.Number || report.ParentRollups[1].IssueNumber != healthy.Number {
				t.Fatalf("parents out of order: %+v", report.ParentRollups)
			}
		})
	}
	for _, failSecondPage := range []bool{false, true} {
		t.Run(fmt.Sprintf("GitHub second page fails=%t", failSecondPage), func(t *testing.T) {
			numbers := make([]int, 101)
			rows := make([]map[string]any, len(numbers))
			for i := range rows {
				numbers[i] = 400 - i
				rows[i] = map[string]any{"number": numbers[i], "html_url": "https://github.com/octo/swarm/issues/" + strconv.Itoa(numbers[i]), "state": "open"}
			}
			var pages []string
			eng, _, _ := githubRollupFixture(t, "github.com", func(r *http.Request, rec *httptest.ResponseRecorder) any {
				if !strings.HasSuffix(r.URL.Path, "/issues/23/sub_issues") {
					t.Fatalf("unexpected tracker request %s", r.URL)
				}
				page := r.URL.Query().Get("page")
				pages = append(pages, page)
				switch page {
				case "1":
					return rows[:100]
				case "2":
					if failSecondPage {
						rec.WriteHeader(http.StatusBadGateway)
						return map[string]string{"message": "second page failed"}
					}
					return rows[100:]
				default:
					t.Fatalf("unexpected page %s", page)
					return nil
				}
			})
			report := scanRollup(t, eng, ProjectPlanOptions{})
			if !slices.Equal(pages, []string{"1", "2"}) {
				t.Fatalf("pages: %v", pages)
			}
			if failSecondPage {
				p := assertRollup(t, report, 23, parentOwnerDecision, false)
				if !slices.Equal(p.Reasons, []parentRollupReason{rollupListFailed}) {
					t.Fatalf("missing native list failure: %+v", p)
				}
				return
			}
			expected := make([]parentChildStatus, len(rows))
			for i := range expected {
				expected[i] = childDraft
			}
			p := assertRollup(t, report, 23, parentInProgress, true, expected...)
			for i, child := range p.Children {
				if child.IssueNumber != numbers[i] {
					t.Fatalf("sibling order changed at %d: got %d want %d", i, child.IssueNumber, numbers[i])
				}
			}
		})
	}
	t.Run("canceled listing", func(t *testing.T) {
		_, eng, tr := setupProjectPlanTestRepo(t)
		parent := rollupFixtureIssue(t, tr, 0, tracker.ParentLabel)
		eng.Tracker = &rollupTestTracker{Tracker: tr, testing: t, parent: parent.Number, listingError: context.Canceled}
		if _, err := eng.RunProjectPlan(t.Context(), ProjectPlanOptions{ScanOpen: true}); err != context.Canceled {
			t.Fatalf("expected canceled scan, got %v", err)
		}
	})
}

func TestProjectPlanParentRollupReadOnly(t *testing.T) {
	root, eng, tr := setupProjectPlanTestRepo(t)
	parent := rollupFixtureIssue(t, tr, 0, tracker.ParentLabel)
	child := rollupFixtureIssue(t, tr, parent.Number)
	spy := &rollupTestTracker{Tracker: tr, testing: t, parent: parent.Number, preview: true}
	eng.Tracker = spy
	store := &rollupTestStore{Store: coordination.NewFileStore(root), testing: t}
	eng.LeaseManager.SetStore(root, store)

	assertParentExcluded := func(report *ProjectPlanReport) {
		t.Helper()
		assertRollup(t, report, parent.Number, parentInProgress, true, childDraft)
		if len(report.BacklogItems) != 1 || report.BacklogItems[0].IssueNumber != child.Number {
			t.Fatalf("expected only the child in backlog: %+v", report.BacklogItems)
		}
		for _, lane := range report.Lanes {
			if slices.Contains(lane.Issues, parent.Number) {
				t.Fatalf("parent included in lane: %+v", lane)
			}
		}
		for _, wave := range report.ExecutionWaves {
			if slices.Contains(wave, parent.Number) {
				t.Fatalf("parent included in wave: %+v", wave)
			}
		}
	}
	preview := scanRollup(t, eng, ProjectPlanOptions{})
	assertParentExcluded(preview)
	if renderBacklogScanMarkdown(preview, false, false) != preview.SummaryMarkdown {
		t.Fatal("re-render changed preview")
	}
	raw, err := MarshalProjectPlanReport(preview, "yaml")
	if err != nil {
		t.Fatal(err)
	}
	var decoded ProjectPlanReport
	if err := yaml.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.ParentRollups, preview.ParentRollups) {
		t.Fatalf("YAML export changed parent rollup: %s", raw)
	}
	childAfterPreview, err := tr.GetIssue(t.Context(), child.Number)
	if err != nil || !reflect.DeepEqual(child, childAfterPreview) {
		t.Fatalf("preview changed child: %+v, %v", childAfterPreview, err)
	}
	spy.preview = false
	applied := scanRollup(t, eng, ProjectPlanOptions{Apply: true, Normalize: true})
	assertParentExcluded(applied)
	after, err := tr.GetIssue(t.Context(), parent.Number)
	if err != nil || !reflect.DeepEqual(parent, after) {
		t.Fatalf("scan mutated parent: before %+v, after %+v, %v", parent, after, err)
	}
	childAfterApply, err := tr.GetIssue(t.Context(), child.Number)
	if err != nil || childAfterApply.Body == child.Body || !slices.Contains(childAfterApply.Labels, "swarm:draft") {
		t.Fatalf("child bypassed normal triage: %+v, %v", childAfterApply, err)
	}
}

func TestRunProjectPlanDependencyEvidence(t *testing.T) {
	root, eng, tr := setupProjectPlanTestRepo(t)
	ctx := t.Context()
	prerequisite, err := tr.CreateIssue(ctx, "Research", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	create := func(title string, n int) int {
		t.Helper()
		wu := &contract.WorkUnit{Objective: title, Acceptance: []string{"Verified"}, Workflow: "feature", DependsOn: []int{n}}
		issue, err := tr.CreateIssue(ctx, title, contract.FormatIssueMarkdown(wu), nil)
		if err != nil {
			t.Fatal(err)
		}
		return issue.Number
	}
	completed := create("Implement the research", prerequisite.Number)
	blocked := create("Wait for missing prerequisite", 999)
	if err := tr.CloseIssueCompleted(ctx, prerequisite.Number); err != nil {
		t.Fatal(err)
	}
	report, err := eng.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, ScanOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	items := map[int]IssueSenseItem{}
	for _, item := range report.BacklogItems {
		items[item.IssueNumber] = item
	}
	if item := items[blocked]; item.RecommendedLabel != "swarm:blocked" || !strings.Contains(strings.Join(item.SafetyNotes, " "), "issue #999 has unavailable or invalid issue evidence") {
		t.Errorf("missing prerequisite: %+v", item)
	}
	if item := items[completed]; item.RecommendedLabel != "swarm:draft" || strings.Contains(strings.Join(item.SafetyNotes, " "), "prerequisite completion") {
		t.Errorf("completed prerequisite: %+v", item)
	}
}

const revisionFixtureBefore = `- id: revise
  title: Original roadmap task
  objective: Deliver original behavior
  acceptance: [Original behavior works]
  expected_writes: [old.go]
`

const revisionFixtureAfter = `- id: sibling
  title: Prepare new prerequisite
  objective: Prepare prerequisite for the revision
  acceptance: [Prerequisite exists]
- id: revise
  title: Revised roadmap task
  objective: Deliver revised behavior
  acceptance: [Revised behavior works]
  expected_writes: [new.go]
  depends_on: [1]
`

func setupRoadmapRevision(t *testing.T) (string, *Engine, *tracker.LocalTracker, ProjectPlanOptions, *tracker.Issue) {
	t.Helper()
	return setupRoadmapRevisionWithSource(t, revisionFixtureBefore, revisionFixtureAfter)
}

func setupRoadmapRevisionWithSource(t *testing.T, before, after string) (string, *Engine, *tracker.LocalTracker, ProjectPlanOptions, *tracker.Issue) {
	t.Helper()
	root, e, tr := setupProjectPlanTestRepo(t)
	remote := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := gitfixture.Command(t, dir, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(remote, "init", "--bare", "-b", "main")
	git(root, "remote", "add", "origin", remote)
	name := filepath.Join(root, "roadmap.yaml")
	write := func(contents string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(contents string) string {
		t.Helper()
		write(contents)
		git(root, "add", "roadmap.yaml")
		git(root, "commit", "-m", "roadmap")
		git(root, "push", "origin", "main")
		return git(root, "rev-parse", "HEAD")
	}
	commit(before)
	base, err := e.RunProjectPlan(t.Context(), ProjectPlanOptions{FromFile: name, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	oid := commit(after)
	write("different uncommitted content")
	return root, e, tr, ProjectPlanOptions{FromFile: "roadmap.yaml", Revision: oid}, base.CreatedIssues[len(base.CreatedIssues)-1]
}

func TestRoadmapRevisionPreviewApply(t *testing.T) {
	_, e, tr, opts, child := setupRoadmapRevision(t)
	ctx := t.Context()
	edited, err := tr.UpdateIssueTitle(ctx, child.Number, "Human title")
	if err != nil {
		t.Fatal(err)
	}
	edited, err = tr.UpdateIssueBody(ctx, child.Number, strings.Replace(edited.Body, "Original behavior works", "Human narrative", 1))
	if err != nil {
		t.Fatal(err)
	}
	report, err := e.RunProjectPlan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.RevisionDeltas) != 2 || report.RevisionDeltas[1].Issue.Body != edited.Body || report.RevisionDeltas[1].Issue.Title != edited.Title {
		t.Fatalf("preview lost delta or human edits: %+v", report)
	}
	if st, _, err := e.LeaseManager.RoadmapState(ctx, child.Number); err != nil || st != nil {
		t.Fatalf("preview wrote state: %+v %v", st, err)
	}
	parent := report.ParentIssue
	opts.ExpectPreview, opts.Apply = report.PreviewDigest, true
	report, err = e.RunProjectPlan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	sibling := report.CreatedIssues[0]
	got, err := tr.GetIssue(ctx, child.Number)
	if err != nil || got.Title != edited.Title || got.Body != edited.Body {
		t.Fatalf("child changed: %+v %v", got, err)
	}
	currentParent, err := tr.GetIssue(ctx, parent.Number)
	if err != nil || currentParent.Title != parent.Title || currentParent.Body != parent.Body {
		t.Fatalf("parent changed: %+v %v", currentParent, err)
	}
	st, rev, err := e.LeaseManager.RoadmapState(ctx, child.Number)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := e.LeaseManager.ResolveWorkUnit(ctx, st, got)
	if err != nil || !slices.Equal(unit.DependsOn, []int{sibling.Number}) || !slices.Equal(unit.ExpectedWrites, []string{"new.go"}) || !slices.Equal(unit.Acceptance, []string{"Revised behavior works"}) {
		t.Fatalf("incorrect effective WorkUnit: %+v %v", unit, err)
	}
	if _, err := e.RunProjectPlan(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if _, after, err := e.LeaseManager.RoadmapState(ctx, child.Number); err != nil || after != rev {
		t.Fatalf("replay changed child: %s %v", after, err)
	}
	if _, err := e.LeaseManager.ApproveTask(ctx, child.Number, "maintainer"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.LeaseManager.Acquire(ctx, child.Number, "maintainer", "mock", "plan", time.Hour, 1); !errors.Is(err, lease.ErrDependenciesUnmet) {
		t.Fatalf("revised dependency did not block claim: %v", err)
	}
}

func TestRoadmapRevisionRefusals(t *testing.T) {
	t.Run("approval wins exact CAS", func(t *testing.T) { testRoadmapReservationOrder(t, true) })
	t.Run("reservation window refuses observed edit", func(t *testing.T) { testRoadmapReservationOrder(t, false) })
	t.Run("cancelled reservation cleanup retries", func(t *testing.T) { testRoadmapReservationOrder(t, false, true) })
	t.Run("edit after binding observation is preserved", testRoadmapPostObservationEdit)
	t.Run("untrusted or missing source", testRoadmapUntrustedCommit)
	t.Run("claim and approval win exact CAS", func(t *testing.T) { testRoadmapReservationOrder(t, true, true) })
	t.Run("conflicting native parent", func(t *testing.T) {
		_, e, tr, opts, child := setupRoadmapRevision(t)
		report, err := e.RunProjectPlan(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		e.Tracker = &conflictingRoadmapParent{Tracker: tr, child: child.Number}
		opts.Apply, opts.ExpectPreview = true, report.PreviewDigest
		if _, err := e.RunProjectPlan(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "conflicting parent") {
			t.Fatalf("accepted conflicting parent: %v", err)
		}
	})
	t.Run("maintainer authority", func(t *testing.T) {
		root, e, tr, opts, _ := setupRoadmapRevision(t)
		report, err := e.RunProjectPlan(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		contributor, err := NewEngine(root, tr.WithUser("contributor", "COLLABORATOR"))
		if err != nil {
			t.Fatal(err)
		}
		opts.Apply, opts.ExpectPreview = true, report.PreviewDigest
		if _, err := contributor.RunProjectPlan(t.Context(), opts); err == nil {
			t.Fatal("contributor applied draft revision")
		}
	})

	t.Run("duplicate child marker", func(t *testing.T) {
		_, e, tr, opts, child := setupRoadmapRevision(t)
		if _, err := tr.CreateIssue(t.Context(), "Duplicate marker", child.Body, []string{"swarm:draft"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.RunProjectPlan(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "duplicate roadmap key") {
			t.Fatalf("accepted duplicate marker: %v", err)
		}
	})
	t.Run("mismatched digest and unreachable tracker", func(t *testing.T) {
		_, e, tr, opts, _ := setupRoadmapRevision(t)
		opts.Apply, opts.ExpectPreview = true, strings.Repeat("0", 64)
		if _, err := e.RunProjectPlan(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "preview") {
			t.Fatalf("accepted mismatched digest: %v", err)
		}
		e.Tracker = &unreachableRoadmapTracker{Tracker: tr}
		if _, err := e.RunProjectPlan(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "tracker unavailable") {
			t.Fatalf("accepted unreachable tracker: %v", err)
		}
	})
	t.Run("external cycle", func(t *testing.T) {
		root, e, tr, opts, child := setupRoadmapRevisionWithSource(t, revisionFixtureBefore, strings.Replace(revisionFixtureAfter, "depends_on: [1]", "depends_on: [3]", 1))
		body := contract.FormatIssueMarkdown(&contract.WorkUnit{Title: "External prerequisite", Objective: "Provide prerequisite", Acceptance: []string{"Works"}, Workflow: "feature", DependsOn: []int{child.Number}})
		issue, err := tr.CreateIssue(t.Context(), "External prerequisite", body, nil)
		if err != nil || issue.Number != 3 {
			t.Fatalf("external prerequisite: %+v %v", issue, err)
		}
		if _, err := e.RunProjectPlan(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("accepted external cycle in %s: %v", root, err)
		}
	})

	for _, race := range []string{"title", "body", "approval", "historical approval"} {
		t.Run(race, func(t *testing.T) {
			_, e, tr, opts, child := setupRoadmapRevision(t)
			ctx := t.Context()
			report, err := e.RunProjectPlan(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			opts.ExpectPreview, opts.Apply = report.PreviewDigest, true
			switch race {
			case "title":
				_, err = tr.UpdateIssueTitle(ctx, child.Number, "Changed after preview")
			case "body":
				_, err = tr.UpdateIssueBody(ctx, child.Number, strings.Replace(child.Body, "Original behavior works", "Edited after preview", 1))
			case "approval", "historical approval":
				_, err = e.LeaseManager.ApproveTask(ctx, child.Number, "maintainer")
				if err == nil && race == "historical approval" {
					if err := tr.RemoveLabel(ctx, child.Number, e.Config.Security.ReadyLabel); err != nil {
						t.Fatal(err)
					}
					err = tr.AddLabels(ctx, child.Number, []string{"swarm:draft"})
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			_, parentRev, err := e.LeaseManager.RoadmapState(ctx, report.ParentIssue.Number)
			if err != nil {
				t.Fatal(err)
			}
			_, childRev, err := e.LeaseManager.RoadmapState(ctx, child.Number)
			if err != nil {
				t.Fatal(err)
			}
			guard := &revisionMutationTracker{Tracker: tr}
			e.Tracker = guard
			if _, err := e.RunProjectPlan(ctx, opts); err == nil {
				t.Fatal("accepted stale preview")
			}
			_, parentAfter, err := e.LeaseManager.RoadmapState(ctx, report.ParentIssue.Number)
			if err != nil || parentAfter != parentRev {
				t.Fatalf("refusal changed parent ledger: %q -> %q, %v", parentRev, parentAfter, err)
			}
			_, childAfter, err := e.LeaseManager.RoadmapState(ctx, child.Number)
			if err != nil || childAfter != childRev {
				t.Fatalf("refusal changed child ledger: %q -> %q, %v", childRev, childAfter, err)
			}
			if guard.writes != 0 {
				t.Fatalf("refusal made %d tracker mutations", guard.writes)
			}
		})
	}
}

type revisionLostCreateTracker struct {
	tracker.Tracker
	creates int
	hide    bool
}

func (r *revisionLostCreateTracker) CreateIssue(ctx context.Context, title, body string, labels []string) (*tracker.Issue, error) {
	r.creates++
	if _, err := r.Tracker.CreateIssue(ctx, title, body, labels); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("response lost")
}

func (r *revisionLostCreateTracker) ListIssues(ctx context.Context, filter tracker.IssueFilter) ([]*tracker.Issue, error) {
	all, err := r.Tracker.ListIssues(ctx, filter)
	if r.hide {
		all = slices.DeleteFunc(all, func(issue *tracker.Issue) bool { return issue.Title == "Prepare new prerequisite" })
	}
	return all, err
}

func TestRoadmapRevisionResume(t *testing.T) {
	t.Run("stale legacy publisher shares creation fence", testRoadmapLegacyDispatchFence)
	_, e, tr, opts, child := setupRoadmapRevision(t)
	ctx := t.Context()
	report, err := e.RunProjectPlan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.ExpectPreview, opts.Apply = report.PreviewDigest, true
	withLoss := &revisionLostCreateTracker{Tracker: tr}
	e.Tracker = withLoss
	if _, err := e.RunProjectPlan(ctx, opts); err == nil || !strings.Contains(err.Error(), "outcome unknown") {
		t.Fatalf("missing response loss: %v", err)
	}
	if _, err := e.LeaseManager.ApproveTask(ctx, child.Number, "maintainer"); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("pending draft approved: %v", err)
	}
	if _, err := e.LeaseManager.Acquire(ctx, child.Number, "maintainer", "mock", "plan", time.Hour, 1); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("pending draft claimed: %v", err)
	}
	withLoss.hide = true
	for range 2 {
		if _, err := e.RunProjectPlan(ctx, opts); err == nil || !strings.Contains(err.Error(), "outcome unknown") {
			t.Fatalf("missing recovery guidance: %v", err)
		}
	}
	if _, err := tr.UpdateIssueBody(ctx, child.Number, child.Body+"\nEdit during ambiguous create."); err != nil {
		t.Fatal(err)
	}
	previewOpts := opts
	previewOpts.Apply, previewOpts.ExpectPreview = false, ""
	if _, err := e.RunProjectPlan(ctx, previewOpts); err == nil || !strings.Contains(err.Error(), "no verified creation number") {
		t.Fatalf("recovery preview accepted an unknown creation: %v", err)
	}
	if _, err := tr.UpdateIssueBody(ctx, child.Number, child.Body); err != nil {
		t.Fatal(err)
	}
	withLoss.hide = false
	report, err = e.RunProjectPlan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if withLoss.creates != 1 || len(report.CreatedIssues) != 1 {
		t.Fatalf("duplicate or missing creation: %d %+v", withLoss.creates, report.CreatedIssues)
	}
}

func TestRoadmapRevisionBootstrapComment(t *testing.T) {
	name := "Coordinate parallel work and learn from each run.yaml"
	path := filepath.Join("..", "..", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, "# #631 owner decision:")
	end := strings.Index(text, "- title: \"Apply a reviewed Git roadmap revision")
	if start < 0 || end <= start {
		t.Fatal("missing owner decision above the bootstrap task")
	}
	before := text[:start] + text[end:]
	_, defaults := loadGoalsAndRules(filepath.Join("..", ".."))
	cfg, err := harness.LoadConfig(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	a, err := contract.DecodeRoadmap(before, before, name, defaults, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := contract.DecodeRoadmap(text, text, name, defaults, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Units) != 13 || !reflect.DeepEqual(a.Units, b.Units) {
		t.Fatalf("owner comment changed the 13 normalized tasks: %d vs %d", len(a.Units), len(b.Units))
	}
	for i, unit := range a.Units {
		if sha256Hex(unit.ID) != sha256Hex(b.Units[i].ID) || contract.RoadmapInputDigest(unit) != contract.RoadmapInputDigest(b.Units[i]) {
			t.Fatalf("owner comment changed step %d identity", i+1)
		}
	}
}

func TestRoadmapRevisionGitHubProjection(t *testing.T) {
	for _, target := range []string{"none", "existing", "sibling", "unlinked-sibling"} {
		t.Run(target, func(t *testing.T) { testRoadmapRevisionGitHubProjection(t, target) })
	}
}

func testRoadmapRevisionGitHubProjection(t *testing.T, target string) {
	interruptSiblingLink := target == "unlinked-sibling"
	editSibling := target == "sibling" || interruptSiblingLink
	oldStep := "- id: old-prerequisite\n  title: Original prerequisite\n  objective: Establish the original prerequisite\n  acceptance: [Original prerequisite exists]\n"
	before := oldStep + revisionFixtureBefore + "  depends_on: [1]\n"
	after := oldStep + strings.Replace(revisionFixtureAfter, "depends_on: [1]", "depends_on: [2]", 1)
	root, localEngine, _, opts, child := setupRoadmapRevisionWithSource(t, before, after)
	childNumber := child.Number
	ctx := t.Context()
	localIssues, err := localEngine.Tracker.ListIssues(ctx, tracker.IssueFilter{State: "all"})
	if err != nil {
		t.Fatal(err)
	}
	// Retain the generated bootstrap issue text and let GitHub own the native state.
	issues := map[int]map[string]any{}
	parents := map[int]int{}
	edges := map[int][]map[string]any{}
	relation := func(number int, repo string, id int) map[string]any {
		return map[string]any{"number": number, "html_url": fmt.Sprintf("https://github.com/%s/issues/%d", repo, number), "id": id}
	}
	for _, issue := range localIssues {
		row := relation(issue.Number, "octo/swarm", 1000+issue.Number)
		row["title"], row["body"], row["state"] = issue.Title, issue.Body, issue.State
		var labels []map[string]string
		for _, label := range issue.Labels {
			labels = append(labels, map[string]string{"name": label})
		}
		row["labels"] = labels
		issues[issue.Number] = row
		parents[issue.Number], err = localEngine.Tracker.ParentIssueNumber(ctx, issue.Number)
		if err != nil {
			t.Fatal(err)
		}
	}
	edges[childNumber] = []map[string]any{relation(2, "octo/swarm", 1002), relation(2, "other/repo", 2002), relation(50, "octo/swarm", 1050)}
	creates, patches, attemptedLinks, removed := 0, 0, 0, 0
	trackerWrites := 0
	var edited, observed, nativeLinks int
	var editedBody string
	edit := func(n int) {
		edited = n
		editedBody = issues[n]["body"].(string) + "\nManual edit before binding."
		issues[n]["body"] = editedBody
	}
	client, err := api.NewRESTClient(api.ClientOptions{Host: "github.com", AuthToken: "fixture", Transport: parentPlanTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			trackerWrites++
		}
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/repos/octo/swarm")
		var result any
		switch {
		case r.URL.Path == "/user":
			result = map[string]string{"login": "maintainer"}
		case path == "/collaborators/maintainer/permission":
			result = map[string]string{"permission": "maintain"}
		case path == "/issues" && r.Method == "GET":
			rows := make([]map[string]any, 0, len(issues))
			for _, issue := range issues {
				rows = append(rows, issue)
			}
			result = rows
		case path == "/issues" && r.Method == "POST":
			creates++
			var req struct {
				Title, Body string
				Labels      []string
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			n := len(issues) + 1
			row := relation(n, "octo/swarm", 1000+n)
			row["title"], row["body"], row["state"] = req.Title, req.Body, "open"
			var labels []map[string]string
			for _, label := range req.Labels {
				labels = append(labels, map[string]string{"name": label})
			}
			row["labels"] = labels
			issues[n], result = row, row
		case strings.HasPrefix(path, "/issues/"):
			parts := strings.Split(strings.TrimPrefix(path, "/issues/"), "/")
			n, _ := strconv.Atoi(parts[0])
			switch {
			case len(parts) == 1 && r.Method == "GET":
				if n == edited {
					observed++
				}
				result = issues[n]
			case len(parts) == 1 && r.Method == "PATCH":
				patches++
				t.Errorf("unexpected existing issue update for #%d", n)
				result = issues[n]
			case len(parts) == 2 && parts[1] == "parent":
				if parents[n] == 0 {
					rec.WriteHeader(404)
					result = map[string]string{"message": "not found"}
				} else {
					result = issues[parents[n]]
				}
			case len(parts) == 2 && parts[1] == "sub_issues" && r.Method == "GET":
				rows := []map[string]any{}
				for child, parent := range parents {
					if parent == n {
						rows = append(rows, issues[child])
					}
				}
				result = rows
			case len(parts) == 2 && parts[1] == "sub_issues" && r.Method == "POST":
				var req map[string]int
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				child := req["sub_issue_id"] - 1000
				if interruptSiblingLink && edited == 0 {
					edit(child)
					rec.WriteHeader(500)
					result = map[string]string{"message": "native link interrupted"}
					break
				}
				parents[child] = n
				nativeLinks++
				if target == "sibling" {
					edit(child)
				}
				result = issues[child]
			case strings.HasSuffix(path, "/dependencies/blocked_by") && r.Method == "GET":
				result = edges[n]
			case strings.HasSuffix(path, "/dependencies/blocked_by") && r.Method == "POST":
				attemptedLinks++
				var req map[string]int
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				if !editSibling && attemptedLinks == 1 {
					rec.WriteHeader(500)
					result = map[string]string{"message": "projection interrupted"}
					break
				}
				dep := req["issue_id"] - 1000
				row := relation(dep, "octo/swarm", req["issue_id"])
				edges[n] = append(edges[n], row)
				if target == "existing" && edited == 0 {
					edit(n)
				}
				result = row
			case strings.HasSuffix(path, "/dependencies/blocked_by/1002") && r.Method == "DELETE":
				removed++
				edges[n] = slices.DeleteFunc(edges[n], func(row map[string]any) bool { return row["id"] == 1002 })
				rec.WriteHeader(204)
				resp := rec.Result()
				resp.Request = r
				return resp, nil
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL)
				rec.WriteHeader(404)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			rec.WriteHeader(404)
		}
		if err := json.NewEncoder(rec).Encode(result); err != nil {
			t.Fatal(err)
		}
		resp := rec.Result()
		resp.Request = r
		return resp, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	gh := tracker.NewGitHubTrackerWithClient("octo", "swarm", client)
	mgr := lease.NewManager(gh, localEngine.Config.Security)
	store := coordination.NewGitStoreWithRemote(root, "origin")
	mgr.SetStore(root, store)
	eng := NewEngineWithManager(root, gh, mgr, localEngine.Config, false, "")
	preview, err := eng.RunProjectPlan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if st, _, err := mgr.RoadmapState(ctx, 1); err != nil || st != nil || creates+patches+attemptedLinks != 0 {
		t.Fatalf("preview changed Git ledger or tracker: %+v %v", st, err)
	}

	opts.Apply, opts.ExpectPreview = true, preview.PreviewDigest
	if !editSibling {
		if _, err := eng.RunProjectPlan(ctx, opts); err == nil || !strings.Contains(err.Error(), "projection interrupted") {
			t.Fatalf("expected interrupted projection: %v", err)
		}
		st, _, err := mgr.RoadmapState(ctx, childNumber)
		if err != nil || st.RoadmapPending == "" {
			t.Fatalf("draft became usable during projection failure: %+v %v", st, err)
		}
	}
	_, err = eng.RunProjectPlan(ctx, opts)
	if target != "none" {
		if interruptSiblingLink {
			if edited != 4 || parents[edited] != 0 || err == nil || !strings.Contains(err.Error(), "native link interrupted") {
				t.Fatalf("expected interrupted native link for edited sibling: issue=%d parent=%d error=%v", edited, parents[edited], err)
			}
		} else if edited == 0 || observed == 0 || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("issue #%d", edited)) {
			t.Fatalf("expected refusal after observing edit: edited=%d reads=%d err=%v", edited, observed, err)
		}
		st, _, readErr := mgr.RoadmapState(ctx, edited)
		if readErr != nil || st == nil || st.Roadmap != nil || st.RoadmapPending != opts.ExpectPreview || issues[edited]["body"] != editedBody {
			t.Fatalf("observed edit changed draft binding or text: %+v %v", st, readErr)
		}
		parent, parentRev, readErr := mgr.RoadmapState(ctx, 1)
		if readErr != nil || parent == nil || !parent.RoadmapPublication.Started || parent.RoadmapPublication.Complete ||
			parent.RoadmapCreations[sha256Hex(opts.FromFile)+":"+sha256Hex("sibling")].Issue != 4 {
			t.Fatalf("missing started journal or known creation: %+v %v", parent, readErr)
		}
		if target == "existing" {
			sibling, _, err := mgr.RoadmapState(ctx, 4)
			if err != nil || sibling == nil || sibling.Roadmap == nil {
				t.Fatalf("missing earlier sibling binding: %+v %v", sibling, err)
			}
		}
		if _, err := eng.RunProjectPlan(ctx, opts); err == nil {
			t.Fatal("ordinary retry accepted observed drift")
		}
		previewOpts := opts
		previewOpts.Apply, previewOpts.ExpectPreview = false, ""
		if target == "existing" {
			parents[edited] = 2
			if _, err := eng.RunProjectPlan(ctx, previewOpts); err == nil || !strings.Contains(err.Error(), "conflicting parent") {
				t.Fatalf("recovery accepted conflicting parent: %v", err)
			}
			parents[edited] = 1
		} else {
			issues[edited]["state"] = "closed"
			if _, err := eng.RunProjectPlan(ctx, previewOpts); !errors.Is(err, lease.ErrClaimFence) {
				t.Fatalf("recovery accepted closed draft: %v", err)
			}
			issues[edited]["state"] = "open"
		}
		recovery, err := eng.RunProjectPlan(ctx, previewOpts)
		if err != nil || !recovery.Recovery || recovery.PreviewDigest == opts.ExpectPreview ||
			len(recovery.RevisionDeltas) != 1 || recovery.RevisionDeltas[0].Issue.Body != editedBody ||
			!strings.Contains(recovery.SummaryMarkdown, editedBody) || recovery.RevisionDeltas[0].Proposed.ID == "" {
			t.Fatalf("recovery preview omitted draft text or proposed contract: %+v %v", recovery, err)
		}
		opts.ExpectPreview = recovery.PreviewDigest
		editedBody += "\nA further edit."
		issues[edited]["body"] = editedBody
		if _, err := eng.RunProjectPlan(ctx, opts); err == nil {
			t.Fatal("accepted stale recovery digest")
		}
		_, afterRead, err := mgr.RoadmapState(ctx, 1)
		wantLinksBeforeRecovery := 1
		if interruptSiblingLink {
			wantLinksBeforeRecovery = 0
		}
		if err != nil || afterRead != parentRev || creates != 1 || patches != 0 || nativeLinks != wantLinksBeforeRecovery {
			t.Fatalf("refusal or preview mutated publication: parent %s -> %s, %v", parentRev, afterRead, err)
		}
		recovery, err = eng.RunProjectPlan(ctx, previewOpts)
		if err != nil {
			t.Fatal(err)
		}
		opts.ExpectPreview = recovery.PreviewDigest
		if _, err := eng.RunProjectPlan(ctx, opts); err != nil {
			t.Fatal(err)
		}
		st, _, err = mgr.RoadmapState(ctx, edited)
		if err != nil || st.Roadmap == nil || st.RoadmapPending != "" || st.ApprovedBy != "" || issues[edited]["body"] != editedBody {
			t.Fatalf("reviewed recovery lost text or draft state: %+v %v", st, err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	_, rev, err := mgr.RoadmapState(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, childRev, err := mgr.RoadmapState(ctx, childNumber)
	if err != nil {
		t.Fatal(err)
	}
	_, siblingRev, err := mgr.RoadmapState(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunProjectPlan(ctx, opts); err != nil {
		t.Fatal(err)
	}
	_, replayChild, err := mgr.RoadmapState(ctx, childNumber)
	if err != nil || childRev != replayChild {
		t.Fatalf("replay changed existing child revision: %q -> %q, %v", childRev, replayChild, err)
	}
	_, replaySibling, err := mgr.RoadmapState(ctx, 4)
	if err != nil || siblingRev != replaySibling {
		t.Fatalf("replay changed sibling revision: %q -> %q, %v", siblingRev, replaySibling, err)
	}
	_, replay, err := mgr.RoadmapState(ctx, 1)
	wantAttempts := 2
	if editSibling {
		wantAttempts = 1
	}
	if err != nil || rev != replay || creates != 1 || patches != 0 || nativeLinks != 1 || attemptedLinks != wantAttempts || removed != 1 || len(edges[childNumber]) != 3 || parents[4] != 1 {
		t.Fatalf("projection replay changed identity or lost edges: rev %q -> %q creates=%d patches=%d links=%d edges=%v parents=%v err=%v", rev, replay, creates, patches, attemptedLinks, edges, parents, err)
	}
	if interruptSiblingLink {
		// A completed replay must verify the live link even though recovery
		// normalized the parent when computing the reviewed digest.
		delete(parents, 4)
		writesBefore := trackerWrites
		if _, err := eng.RunProjectPlan(ctx, opts); err == nil || !strings.Contains(err.Error(), "issue #4 differs from its completed roadmap binding") {
			t.Fatalf("expected an issue-specific binding refusal after removing the native parent link, got %v", err)
		}
		for _, issue := range []struct {
			number int
			rev    string
		}{{1, rev}, {childNumber, childRev}, {4, siblingRev}} {
			_, after, err := mgr.RoadmapState(ctx, issue.number)
			if err != nil || after != issue.rev {
				t.Errorf("refused replay changed issue #%d ledger revision: %q -> %q, %v", issue.number, issue.rev, after, err)
			}
		}
		if trackerWrites != writesBefore || parents[4] != 0 {
			t.Errorf("refused replay changed tracker state: writes %d -> %d, sibling parent #%d", writesBefore, trackerWrites, parents[4])
		}
	}
}

type revisionMutationTracker struct {
	tracker.Tracker
	writes int
}

func (r *revisionMutationTracker) CreateIssue(ctx context.Context, title, body string, labels []string) (*tracker.Issue, error) {
	r.writes++
	return r.Tracker.CreateIssue(ctx, title, body, labels)
}

func (r *revisionMutationTracker) LinkSubIssue(ctx context.Context, parent, child int) error {
	r.writes++
	return r.Tracker.LinkSubIssue(ctx, parent, child)
}

func (r *revisionMutationTracker) LinkBlockedBy(ctx context.Context, issue, dependency int) error {
	r.writes++
	return r.Tracker.LinkBlockedBy(ctx, issue, dependency)
}

func (r *revisionMutationTracker) UpdateIssueTitle(ctx context.Context, issue int, title string) (*tracker.Issue, error) {
	r.writes++
	return r.Tracker.UpdateIssueTitle(ctx, issue, title)
}

func (r *revisionMutationTracker) UpdateIssueBody(ctx context.Context, issue int, body string) (*tracker.Issue, error) {
	r.writes++
	return r.Tracker.UpdateIssueBody(ctx, issue, body)
}

type revisionCASStore struct {
	coordination.Store
	issue         int
	before, after func()
	beforeBinding func()
	failRelease   bool
}

func (s *revisionCASStore) CompareAndSwap(ctx context.Context, n int, expected string, data []byte) (string, error) {
	var candidate lease.IssueState
	if n != s.issue || json.Unmarshal(data, &candidate) != nil {
		return s.Store.CompareAndSwap(ctx, n, expected, data)
	}
	if candidate.RoadmapPending == "" {
		if candidate.Roadmap != nil && s.beforeBinding != nil {
			hook := s.beforeBinding
			s.beforeBinding = nil
			hook()
		}
		if candidate.Roadmap == nil && s.failRelease {
			s.failRelease = false
			return "", errors.New("interrupted reservation release")
		}
		return s.Store.CompareAndSwap(ctx, n, expected, data)
	}
	if hook := s.before; hook != nil {
		s.before = nil
		hook()
	}
	rev, err := s.Store.CompareAndSwap(ctx, n, expected, data)
	if err == nil {
		if hook := s.after; hook != nil {
			s.after = nil
			hook()
		}
	}
	return rev, err
}

func testRoadmapReservationOrder(t *testing.T, approvalWins bool, claim ...bool) {
	t.Helper()
	root, e, tr, opts, child := setupRoadmapRevision(t)
	ctx := t.Context()
	preview, err := e.RunProjectPlan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Apply, opts.ExpectPreview = true, preview.PreviewDigest
	original := e.LeaseManager
	store := &revisionCASStore{Store: original.Store(), issue: child.Number, failRelease: !approvalWins && len(claim) > 0 && claim[0]}
	guard := &revisionMutationTracker{Tracker: tr}
	maintainer := lease.NewManager(guard, e.Config.Security)
	maintainer.SetStore(root, store)
	e.Tracker, e.LeaseManager = guard, maintainer
	liveBody := child.Body + "\nAn edit after the reservation observation."
	var competitorRev string
	if approvalWins {
		store.before = func() {
			if _, err := original.ApproveTask(ctx, child.Number, "maintainer"); err != nil {
				t.Fatal(err)
			}
			if len(claim) > 0 && claim[0] {
				if _, err := original.Acquire(ctx, child.Number, "maintainer", "mock", "plan", time.Hour, 1); err != nil {
					t.Fatal(err)
				}
			}
			_, rev, err := original.RoadmapState(ctx, child.Number)
			if err != nil {
				t.Fatal(err)
			}
			competitorRev = rev
		}
	} else {
		store.before = func() {
			if _, err := tr.UpdateIssueBody(ctx, child.Number, liveBody); err != nil {
				t.Fatal(err)
			}
		}
		store.after = func() {
			if _, err := original.ApproveTask(ctx, child.Number, "maintainer"); !errors.Is(err, lease.ErrClaimFence) {
				t.Fatalf("pending draft approved: %v", err)
			}
			if _, err := original.Acquire(ctx, child.Number, "maintainer", "mock", "plan", time.Hour, 1); !errors.Is(err, lease.ErrClaimFence) {
				t.Fatalf("pending draft acquired: %v", err)
			}
		}
	}
	_, err = e.RunProjectPlan(ctx, opts)
	if guard.writes != 0 {
		t.Fatalf("reservation refusal made %d tracker mutations", guard.writes)
	}
	st, childRev, readErr := original.RoadmapState(ctx, child.Number)
	if readErr != nil {
		t.Fatal(readErr)
	}
	parent, _, readErr := original.RoadmapState(ctx, preview.ParentIssue.Number)
	if readErr != nil || parent == nil || !parent.RoadmapPublication.Cancelled || parent.RoadmapPublication.Started {
		t.Fatalf("unstarted journal was not cancelled: %+v %v", parent, readErr)
	}
	if approvalWins {
		if !errors.Is(err, lease.ErrClaimFence) || childRev != competitorRev || st.ApprovedBy != "maintainer" || st.Roadmap != nil || st.RoadmapPending != "" || len(claim) > 0 && claim[0] && st.Lease.Status != "active" {
			t.Fatalf("approval race: %+v %v", st, err)
		}
		issues, err := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"})
		if err != nil || len(issues) != 2 {
			t.Fatalf("losing revision created a sibling: %v %v", issues, err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("issue #%d", child.Number)) {
		t.Fatalf("expected reservation-window refusal: %v", err)
	}

	if len(claim) > 0 && claim[0] {
		if !strings.Contains(err.Error(), "interrupted reservation release") || st.RoadmapPending != opts.ExpectPreview {
			t.Fatalf("interrupted release lost the pending reservation: %+v %v", st, err)
		}
		if _, err := e.RunProjectPlan(ctx, opts); err == nil || !strings.Contains(err.Error(), "was cancelled") {
			t.Fatalf("cleanup retry did not report cancellation: %v", err)
		}
		st, _, readErr = original.RoadmapState(ctx, child.Number)
		if readErr != nil {
			t.Fatal(readErr)
		}
	}
	live, err := tr.GetIssue(ctx, child.Number)
	if err != nil || live.Body != liveBody || st.Roadmap != nil || st.RoadmapPending != "" {
		t.Fatalf("reservation refusal lost the edit or retained a binding or token: %+v %v", st, err)
	}
	issues, err := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"})
	if err != nil || len(issues) != 2 {
		t.Fatalf("reservation refusal created a sibling: %v %v", issues, err)
	}

	cancelledToken := opts.ExpectPreview
	opts.Apply, opts.ExpectPreview = false, ""
	fresh, err := e.RunProjectPlan(ctx, opts)
	if err != nil || fresh.PreviewDigest == cancelledToken {
		t.Fatalf("fresh preview did not reflect the edit: %+v %v", fresh, err)
	}
	opts.Apply, opts.ExpectPreview = true, fresh.PreviewDigest
	store.after = func() {
		_, rev, err := original.RoadmapState(ctx, child.Number)
		if err != nil {
			t.Fatal(err)
		}
		if err := original.SaveRoadmapDraft(ctx, child.Number, rev, preview.ParentIssue.Number, "", cancelledToken, nil, true); !errors.Is(err, lease.ErrClaimFence) {
			t.Fatalf("stale cleanup did not fence the successor token: %v", err)
		}
	}
	if _, err := e.RunProjectPlan(ctx, opts); err != nil || store.after != nil {
		t.Fatalf("fresh apply did not finish under successor token: %v", err)
	}

}

func testRoadmapPostObservationEdit(t *testing.T) {
	root, e, tr, opts, child := setupRoadmapRevision(t)
	ctx := t.Context()
	preview, err := e.RunProjectPlan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	body := child.Body + "\nEdit after final observation."
	store := &revisionCASStore{Store: e.LeaseManager.Store(), issue: child.Number}
	store.beforeBinding = func() {
		if _, err := tr.UpdateIssueBody(ctx, child.Number, body); err != nil {
			t.Fatal(err)
		}
	}
	guard := &revisionMutationTracker{Tracker: tr}
	e.Tracker = guard
	e.LeaseManager = lease.NewManager(guard, e.Config.Security)
	e.LeaseManager.SetStore(root, store)
	opts.Apply, opts.ExpectPreview = true, preview.PreviewDigest
	if _, err := e.RunProjectPlan(ctx, opts); err != nil || store.beforeBinding != nil {
		t.Fatalf("binding did not preserve a post-observation edit: %v", err)
	}
	live, err := tr.GetIssue(ctx, child.Number)
	if err != nil || live.Body != body || live.Title != child.Title || guard.writes != 2 {
		t.Fatalf("post-observation text or publication writes changed: %+v writes=%d %v", live, guard.writes, err)
	}
	st, _, err := e.LeaseManager.RoadmapState(ctx, child.Number)
	if err != nil || st.Roadmap == nil || st.ApprovedBy != "" || st.RoadmapPending != "" {
		t.Fatalf("binding did not leave an unapproved draft: %+v %v", st, err)
	}
	unit, err := e.LeaseManager.ResolveWorkUnit(ctx, st, live)
	if err != nil || !slices.Equal(unit.Acceptance, []string{"Revised behavior works"}) {
		t.Fatalf("binding did not resolve the reviewed Git contract: %+v %v", unit, err)
	}
	if _, err := e.LeaseManager.Acquire(ctx, child.Number, "maintainer", "mock", "plan", time.Hour, 1); err == nil {
		t.Fatal("revised draft was claimable before approval")
	}
}

func testRoadmapUntrustedCommit(t *testing.T) {
	t.Helper()
	root, e, _, opts, _ := setupRoadmapRevision(t)
	out, err := gitfixture.Command(t, root, "commit", "--allow-empty", "-m", "local-only revision").CombinedOutput()
	if err != nil {
		t.Fatalf("commit: %v %s", err, out)
	}
	out, err = gitfixture.Command(t, root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	opts.Revision = strings.TrimSpace(string(out))
	if _, err := e.RunProjectPlan(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "reachable") {
		t.Fatalf("untrusted commit passed: %v", err)
	}
	opts.Revision = strings.Repeat("1", 40)
	if _, err := e.RunProjectPlan(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("missing commit passed: %v", err)
	}
}

type conflictingRoadmapParent struct {
	tracker.Tracker
	child int
}

func (f *conflictingRoadmapParent) ParentIssueNumber(ctx context.Context, n int) (int, error) {
	if n == f.child {
		return 900, nil
	}
	return f.Tracker.ParentIssueNumber(ctx, n)
}

type legacyRoadmapDispatchStore struct {
	coordination.Store
	once func()
}

func (s *legacyRoadmapDispatchStore) CompareAndSwap(ctx context.Context, n int, rev string, raw []byte) (string, error) {
	var st lease.IssueState
	if s.once != nil && json.Unmarshal(raw, &st) == nil {
		for _, creation := range st.RoadmapCreations {
			if creation.Dispatching {
				callback := s.once
				s.once = nil
				callback()
				break
			}
		}
	}
	return s.Store.CompareAndSwap(ctx, n, rev, raw)
}

func testRoadmapLegacyDispatchFence(t *testing.T) {
	root, reviewed, tr, opts, _ := setupRoadmapRevision(t)
	source := filepath.Join(root, "roadmap.yaml")
	siblingOnly, _, _ := strings.Cut(revisionFixtureAfter, "- id: revise")
	if err := os.WriteFile(source, []byte(revisionFixtureBefore+siblingOnly), 0600); err != nil {
		t.Fatal(err)
	}
	legacy, err := NewEngine(root, tr)
	if err != nil {
		t.Fatal(err)
	}
	store := &legacyRoadmapDispatchStore{Store: reviewed.LeaseManager.Store()}
	legacy.LeaseManager.SetStore(root, store)
	store.once = func() {
		preview, err := reviewed.RunProjectPlan(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		opts.Apply, opts.ExpectPreview = true, preview.PreviewDigest
		if _, err := reviewed.RunProjectPlan(t.Context(), opts); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := legacy.RunProjectPlan(t.Context(), ProjectPlanOptions{FromFile: source, Apply: true}); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("stale legacy publisher bypassed shared create reservation: %v", err)
	}
	issues, err := tr.ListIssues(t.Context(), tracker.IssueFilter{State: "all"})
	if err != nil || len(issues) != 3 {
		t.Fatalf("expected one sibling, got %v (%v)", issues, err)
	}
}

type unreachableRoadmapTracker struct{ tracker.Tracker }

func (f *unreachableRoadmapTracker) ListIssues(context.Context, tracker.IssueFilter) ([]*tracker.Issue, error) {
	return nil, fmt.Errorf("tracker unavailable")
}
