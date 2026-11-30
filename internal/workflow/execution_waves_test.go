package workflow

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/supernovae/swarmos/internal/contract"
)

func TestBacklogWavesRespectDependenciesBeforeOverlap(t *testing.T) {
	root, engine, tr := setupProjectPlanTestRepo(t)
	ctx := context.Background()
	for i, spec := range []struct {
		path string
		deps []int
	}{
		{"internal/api/handler.go", []int{2}},
		{"internal/api/handler.go", nil},
		{"docs/guide.md", nil},
		{"docs/guide.md", nil},
		{"docs/a.md", []int{6}},
		{"docs/b.md", []int{5}},
		{"docs/c.md", []int{6}},
	} {
		title := fmt.Sprintf("Change %d", i+1)
		body := contract.FormatIssueMarkdown(&contract.WorkUnit{
			Objective: "Update " + spec.path, Acceptance: []string{"The example works"},
			Workflow: "feature", DependsOn: spec.deps, ExpectedWrites: contract.ExpectedWritePaths{spec.path},
		})
		issue, err := tr.CreateIssue(ctx, title, body, nil)
		if err != nil || issue.Number != i+1 {
			t.Fatalf("create issue %d: %v, %v", i+1, issue, err)
		}
	}
	report, err := engine.RunProjectPlan(ctx, ProjectPlanOptions{RepoRoot: root, ScanOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := [][]int{{2, 3}, {1, 4}}; !reflect.DeepEqual(report.ExecutionWaves, want) {
		t.Fatalf("execution waves %v, want %v", report.ExecutionWaves, want)
	}
	if !slices.Equal(report.UnscheduledIssues, []int{5, 6, 7}) {
		t.Fatalf("unscheduled issues %v", report.UnscheduledIssues)
	}
	_, blocked, ok := strings.Cut(report.SummaryMarkdown, "dependency cycle")
	for _, ref := range []string{"#5", "#6", "#7"} {
		if !ok || !strings.Contains(blocked, ref) {
			t.Fatalf("missing cycle or downstream issue %s in wave summary", ref)
		}
	}
	// A tracker can list newer issues first. The same graph must give the
	// same waves and blocked list regardless of retrieval order.
	slices.Reverse(report.BacklogItems)
	waves, unscheduled := computeExecutionWaves(report.BacklogItems)
	if !reflect.DeepEqual(waves, report.ExecutionWaves) || !slices.Equal(unscheduled, report.UnscheduledIssues) {
		t.Fatalf("reversed input produced %v, %v", waves, unscheduled)
	}
}
