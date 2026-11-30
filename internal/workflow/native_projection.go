package workflow

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/tracker"
)

// ProjectDependencies mirrors body dependencies without changing their authority.
func ProjectDependencies(ctx context.Context, tr tracker.Tracker, number int, deps []int, warn func(string)) {
	seen := map[int]bool{}
	for _, dep := range deps {
		if dep == number || seen[dep] {
			continue
		}
		seen[dep] = true
		if err := tr.LinkBlockedBy(ctx, number, dep); err != nil && warn != nil {
			warn(fmt.Sprintf("issue #%d blocked-by #%d projection: %v", number, dep, err))
		}
	}
}

func projectIssueDependencies(ctx context.Context, tr tracker.Tracker, issue *tracker.Issue, warn func(string)) {
	wu, err := contract.ParseWorkUnitFromIssue(issue.Number, issue.Title, issue.Body)
	if err != nil {
		if warn != nil {
			warn(fmt.Sprintf("issue #%d dependency projection unavailable: %v", issue.Number, err))
		}
		return
	}
	ProjectDependencies(ctx, tr, issue.Number, wu.DependsOn, warn)
}

func projectChildOrder(ctx context.Context, tr tracker.Tracker, parent int, children []int, warn func(string)) {
	if err := tr.OrderSubIssues(ctx, parent, children); err != nil && warn != nil {
		warn(fmt.Sprintf("issue #%d sub-issue priority projection: %v", parent, err))
	}
}

type roadmapDependencyTracker interface {
	UpstreamRepo() string
	RemoveRoadmapDependency(context.Context, int, int) error
}

func reconcileRoadmapDependencies(ctx context.Context, tr tracker.Tracker, n int, old, newDeps []int) error {
	if tr.BackendName() == "local" {
		return nil
	}
	native, ok := tr.(roadmapDependencyTracker)
	if !ok {
		return fmt.Errorf("cannot reconcile roadmap dependencies for issue #%d on %s", n, tr.BackendName())
	}
	for _, dep := range newDeps {
		if err := tr.LinkBlockedBy(ctx, n, dep); err != nil {
			return err
		}
	}
	for _, dep := range old {
		if !slices.Contains(newDeps, dep) {
			if err := native.RemoveRoadmapDependency(ctx, n, dep); err != nil {
				return err
			}
		}
	}
	return verifyRoadmapDependencies(ctx, tr, n, old, newDeps)
}

func verifyRoadmapDependencies(ctx context.Context, tr tracker.Tracker, n int, old, newDeps []int) error {
	if tr.BackendName() == "local" {
		return nil
	}
	native, ok := tr.(roadmapDependencyTracker)
	if !ok {
		return fmt.Errorf("cannot verify roadmap dependencies for issue #%d", n)
	}
	refs, err := tr.ListBlockedBy(ctx, n)
	if err != nil {
		return err
	}
	seen := map[int]bool{}
	for _, ref := range refs {
		if strings.EqualFold(ref.Owner+"/"+ref.Repo, native.UpstreamRepo()) {
			seen[ref.Number] = true
		}
	}
	for _, dep := range newDeps {
		if !seen[dep] {
			return fmt.Errorf("issue #%d is missing projected prerequisite #%d", n, dep)
		}
	}
	for _, dep := range old {
		if seen[dep] && !slices.Contains(newDeps, dep) {
			return fmt.Errorf("issue #%d still has obsolete prerequisite #%d", n, dep)
		}
	}
	return nil
}
