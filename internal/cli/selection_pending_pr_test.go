package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/supernovae/swarmos/internal/agent"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/registry"
	"github.com/supernovae/swarmos/internal/sandbox"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workflow"
	"gopkg.in/yaml.v3"
)

const pendingTestRepo = "owner/repo"

type pendingPRTracker struct {
	tracker.Tracker
	local    bool
	upstream string
	issues   []*tracker.Issue
	prs      map[int]*tracker.PullRequest
	lookups  []int
	prLists  int
	onLookup func()
	parents  map[int]int
}

func (tr *pendingPRTracker) BackendName() string {
	if tr.local {
		return "local"
	}
	return "github (" + pendingTestRepo + ")"
}

func (tr *pendingPRTracker) UpstreamRepo() string { return tr.upstream }

func (tr *pendingPRTracker) ListIssues(ctx context.Context, filter tracker.IssueFilter) ([]*tracker.Issue, error) {
	if tr.issues != nil && len(filter.Labels) == 0 {
		return tr.issues, nil
	}
	return tr.Tracker.ListIssues(ctx, filter)
}

func (tr *pendingPRTracker) ParentIssueNumber(ctx context.Context, n int) (int, error) {
	if parent := tr.parents[n]; parent != 0 {
		return parent, nil
	}
	return tr.Tracker.ParentIssueNumber(ctx, n)
}

func (tr *pendingPRTracker) ListPullRequests(context.Context, tracker.PullRequestFilter) ([]*tracker.PullRequest, error) {
	tr.prLists++
	return slices.Collect(maps.Values(tr.prs)), nil
}

func (tr *pendingPRTracker) GetPullRequest(_ context.Context, n int) (*tracker.PullRequest, error) {
	tr.lookups = append(tr.lookups, n)
	if tr.onLookup != nil {
		tr.onLookup()
	}
	pr, ok := tr.prs[n]
	if !ok {
		return nil, errors.New("PR unavailable")
	}
	return pr, nil
}

func pendingTestLink(st *lease.IssueState, number int) *tracker.PullRequest {
	st.PRNumber = number
	st.PRURL = fmt.Sprintf("https://github.com/%s/pull/%d", pendingTestRepo, number)
	st.Branch = fmt.Sprintf("swarm/issue-%d", st.Lease.IssueNumber)
	st.SubmittedHeadSHA = "published-head"
	return &tracker.PullRequest{
		Number: number, HTMLURL: st.PRURL, Head: st.Branch, HeadSHA: st.SubmittedHeadSHA,
		HeadRepo: pendingTestRepo, BaseRepo: pendingTestRepo, State: "open", Draft: true,
	}
}

func pendingTestIssues(t *testing.T, f *cliFixture, numbers ...int) []*tracker.Issue {
	t.Helper()
	var issues []*tracker.Issue
	for _, n := range numbers {
		issue, err := f.tracker.GetIssue(t.Context(), n)
		if err != nil {
			t.Fatal(err)
		}
		issues = append(issues, issue)
	}
	return issues
}

func pendingTestSelect(t *testing.T, f *cliFixture, tr tracker.Tracker) (*pulledWorkUnit, string, error) {
	t.Helper()
	cfg, err := harness.LoadConfig(f.root)
	if err != nil {
		t.Fatal(err)
	}
	mgr := lease.NewManager(tr, cfg.Security)
	mgr.SetStore(f.root, f.manager.Store())
	opts := f.options(&RootOptions{RepoRoot: f.root, inspectAgent: func(name string, cfg *contract.SwarmConfig, _ bool, role string, opts agent.RunnerOptions, policy string) (string, sandbox.ToolCapabilityReport, error) {
		// The GitHub-shaped tracker shares a local fixture and its mock agents.
		return agent.InspectWithOptions(name, cfg, true, role, opts, policy)
	}})
	cmd := f.command(opts)
	var diagnostics bytes.Buffer
	cmd.SetErr(&diagnostics)
	cmd.SetOut(io.Discard)
	result, err := pullNextReadyIssueResolved(t.Context(), cmd, opts, false, workflow.WorkOptions{ManualClaim: true, AgentName: "mock", Phase: "all"}, time.Hour, func(*cobra.Command, registry.RepoEntry) (tracker.Tracker, *lease.Manager, *contract.SwarmConfig, error) {
		return tr, mgr, cfg, nil
	})
	return result, diagnostics.String(), err
}

func TestPendingPROverlapSelection(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"released", "completed"} {
		t.Run(status, func(t *testing.T) {
			f := newCLIFixture(t)
			overlap := f.createTouching(t, "docs/shared.md")
			free := f.createTouching(t, "docs/free.md")
			linked := f.createTouching(t, "docs/shared.md")
			f.claimInFlight(t, linked)
			tr := &pendingPRTracker{Tracker: f.tracker, upstream: pendingTestRepo, prs: map[int]*tracker.PullRequest{
				91: {Number: 91, State: "open", Body: fmt.Sprintf("Closes #%d", overlap)},
			}}
			candidates := pendingTestIssues(t, f, overlap, free)
			rank := func() *overlapSelection {
				t.Helper()
				_, scores, err := orderByOverlap(t.Context(), tr, f.manager.GetCurrentState, f.root, candidates, time.Now(), io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				return scores[overlap]
			}
			editSelectionState(t, f, linked, func(st *lease.IssueState) { st.Lease.Status = "released" })
			if score := rank(); score.Score != 0 || len(tr.lookups) != 0 || tr.prLists != 0 {
				t.Fatalf("description-only evidence consulted or scored: %+v, lookups %v, PR lists %d", score, tr.lookups, tr.prLists)
			}
			editSelectionState(t, f, linked, func(st *lease.IssueState) {
				st.Lease.Status = "active"
				tr.prs[90] = pendingTestLink(st, 90)
				tr.prs[90].Body = fmt.Sprintf("Closes #%d", free)
			})
			if score := rank(); score.Score != 1 || score.InFlight != 1 || len(score.PRMatches) != 1 || score.PRMatches[0].IssueNumber != linked {
				t.Fatalf("active and pending issue counted incorrectly: %+v", score)
			}
			editSelectionState(t, f, linked, func(st *lease.IssueState) {
				st.Lease.Status = status
				if status == "completed" {
					st.Lease.Phase = "submitted"
				}
			})
			tr.lookups = nil
			got, diagnostics, err := pendingTestSelect(t, f, tr)
			if err != nil || got.Issue.Number != free {
				t.Fatalf("disjoint issue #%d should win: %+v, %v\n%s", free, got, err, diagnostics)
			}
			if f.state(t, free).Lease.ClaimID == "" || f.state(t, overlap).Lease.ClaimID != "" ||
				got.Overlap.InFlight != 0 || !got.Overlap.Complete || !slices.Equal(got.Overlap.Deferred, []int{overlap}) ||
				!slices.Equal(tr.lookups, []int{90}) || tr.prLists != 0 || !strings.Contains(diagnostics, fmt.Sprintf("PR #90 for issue #%d on docs/shared.md", linked)) {
				t.Fatalf("unexpected claim or explanation: %+v, lookups %v\n%s", got.Overlap, tr.lookups, diagnostics)
			}
		})
	}
}

func TestPendingPROverlapSnapshot(t *testing.T) {
	t.Parallel()
	f := newCLIFixture(t)
	match := f.createTouching(t, "docs/shared.md")
	free := f.createTouching(t, "docs/free.md")
	linked := f.createTouching(t, "docs/shared.md")
	candidates := pendingTestIssues(t, f, match, free)
	peer := pendingTestIssues(t, f, linked)[0]
	base := f.state(t, linked)
	base.Lease.Status = "released"
	originalPR := pendingTestLink(base, 90)

	withoutWrites := *peer
	wu, err := contract.ParseWorkUnitFromIssueWithRoot(peer.Number, peer.Title, peer.Body, f.root)
	if err != nil {
		t.Fatal(err)
	}
	wu.ExpectedWrites = nil
	raw, err := yaml.Marshal(wu)
	if err != nil {
		t.Fatal(err)
	}
	withoutWrites.Body = "```yaml\n" + string(raw) + "```\n"
	withoutWritesDigest := contract.DigestWorkUnit(wu)

	for _, tc := range []struct {
		name    string
		edit    func(*lease.IssueState, *tracker.PullRequest, *pendingPRTracker)
		score   int
		partial bool
		lookups int
	}{
		{name: "published head", score: 1, lookups: 1},
		{name: "closed", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) {
			pr.State, pr.HeadSHA = "closed", ""
		}, lookups: 1},
		{name: "merged", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) {
			pr.State, pr.HeadSHA, pr.Merged = "closed", "", true
		}, lookups: 1},
		{name: "contradictory", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) { pr.Merged = true }, partial: true, lookups: 1},
		{name: "unknown state", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) { pr.State = "unknown" }, partial: true, lookups: 1},
		{name: "missing recorded head", edit: func(st *lease.IssueState, _ *tracker.PullRequest, _ *pendingPRTracker) {
			st.HeadSHA, st.SubmittedHeadSHA = "published-head", ""
		}, partial: true, lookups: 1},
		{name: "missing observed head", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) { pr.HeadSHA = "" }, partial: true, lookups: 1},
		{name: "moving head", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) { pr.HeadSHA = "revised" }, partial: true, lookups: 1},
		{name: "refreshed published head", edit: func(st *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) {
			st.SubmittedHeadSHA, pr.HeadSHA = "revised", "revised"
		}, score: 1, lookups: 1},
		{name: "legacy published head", edit: func(st *lease.IssueState, _ *tracker.PullRequest, _ *pendingPRTracker) {
			st.Lease.Status, st.Lease.Phase = "completed", "submitted"
			st.HeadSHA, st.SubmittedHeadSHA = st.SubmittedHeadSHA, ""
		}, score: 1, lookups: 1},
		{name: "lookup failure", edit: func(_ *lease.IssueState, _ *tracker.PullRequest, tr *pendingPRTracker) { delete(tr.prs, 90) }, partial: true, lookups: 1},
		{name: "nil response", edit: func(_ *lease.IssueState, _ *tracker.PullRequest, tr *pendingPRTracker) { tr.prs[90] = nil }, partial: true, lookups: 1},
		{name: "wrong number", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) { pr.Number++ }, partial: true, lookups: 1},
		{name: "wrong URL", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) { pr.HTMLURL += "1" }, partial: true, lookups: 1},
		{name: "wrong branch", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) { pr.Head = "other" }, partial: true, lookups: 1},
		{name: "wrong base repo", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) { pr.BaseRepo = "other/repo" }, partial: true, lookups: 1},
		{name: "wrong head repo", edit: func(_ *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) { pr.HeadRepo = "other/repo" }, partial: true, lookups: 1},
		{name: "recorded fork", edit: func(st *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) {
			st.ForkRepo, pr.HeadRepo = "fork/repo", "Fork/Repo"
		}, score: 1, lookups: 1},
		{name: "unknown upstream", edit: func(_ *lease.IssueState, _ *tracker.PullRequest, tr *pendingPRTracker) { tr.upstream = "" }, partial: true},
		{name: "stale declaration", edit: func(st *lease.IssueState, _ *tracker.PullRequest, _ *pendingPRTracker) { st.TaskDigest = "stale" }, partial: true, lookups: 1},
		{name: "invalid declaration", edit: func(_ *lease.IssueState, _ *tracker.PullRequest, tr *pendingPRTracker) {
			invalid := *peer
			invalid.Body = "invalid contract"
			tr.issues = []*tracker.Issue{&invalid}
		}, partial: true, lookups: 1},
		{name: "missing declaration", edit: func(st *lease.IssueState, _ *tracker.PullRequest, tr *pendingPRTracker) {
			st.TaskDigest = withoutWritesDigest
			tr.issues = []*tracker.Issue{&withoutWrites}
		}, partial: true, lookups: 1},
		{name: "uncertain PR with active lease", edit: func(st *lease.IssueState, pr *tracker.PullRequest, _ *pendingPRTracker) {
			st.Lease.Status, st.Lease.ExpiresAt = "active", time.Now().Add(time.Hour)
			pr.HeadSHA = "revised"
		}, score: 1, partial: true, lookups: 1},
		{name: "local backend", edit: func(_ *lease.IssueState, _ *tracker.PullRequest, tr *pendingPRTracker) { tr.local = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, pr := *base, *originalPR
			tr := &pendingPRTracker{upstream: pendingTestRepo, issues: []*tracker.Issue{peer}, prs: map[int]*tracker.PullRequest{90: &pr}}
			if tc.edit != nil {
				tc.edit(&st, &pr, tr)
			}
			ordered, scores, err := orderByOverlap(t.Context(), tr, func(context.Context, int) (*lease.IssueState, error) { return &st, nil }, f.root, candidates, time.Now(), io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			want := []int{match, free}
			if tc.score > 0 {
				want = []int{free, match}
			}
			got := scores[match]
			if !slices.Equal(issueNumbers(ordered), want) || got.Score != tc.score || got.Complete == tc.partial || len(tr.lookups) != tc.lookups {
				t.Fatalf("order %v, score %+v, lookups %v", issueNumbers(ordered), got, tr.lookups)
			}
			if tc.partial && tc.score == 0 && !slices.Equal(got.UnknownWith, []int{linked}) {
				t.Fatalf("unknown overlap must identify #%d: %+v", linked, got)
			}
		})
	}

	t.Run("sorted budget and ambiguous links", func(t *testing.T) {
		tr := &pendingPRTracker{upstream: pendingTestRepo, prs: make(map[int]*tracker.PullRequest)}
		states := make(map[int]*lease.IssueState)
		for i := range 23 {
			issue := *peer
			issue.Number = 100 + i
			tr.issues = append(tr.issues, &issue)
			st := *base
			st.Lease.IssueNumber = issue.Number
			pr := i + 1
			if i == 1 {
				pr = 1
			} // Two issues record the same PR.
			response := pendingTestLink(&st, pr)
			response.State = "closed"
			tr.prs[pr] = response
			states[issue.Number] = &st
		}
		read := func(_ context.Context, n int) (*lease.IssueState, error) { return states[n], nil }
		var previous map[int]*overlapSelection
		for range 2 {
			tr.lookups = nil
			ordered, scores, err := orderByOverlap(t.Context(), tr, read, f.root, candidates, time.Now(), io.Discard)
			if err != nil || !slices.Equal(issueNumbers(ordered), []int{match, free}) {
				t.Fatalf("ready order: %v, %v", issueNumbers(ordered), err)
			}
			if len(tr.lookups) != 20 || tr.lookups[0] != 3 || tr.lookups[19] != 22 || !slices.IsSorted(tr.lookups) ||
				scores[match].Complete || !slices.Equal(scores[match].UnknownWith, []int{100, 101, 122}) {
				t.Fatalf("budget result: %+v, lookups %v", scores[match], tr.lookups)
			}
			if previous != nil && !reflect.DeepEqual(previous, scores) {
				t.Fatalf("scores depend on issue listing order: %+v, %+v", previous[match], scores[match])
			}
			previous = scores
			slices.Reverse(tr.issues)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tr.onLookup = cancel
		tr.lookups = nil
		if _, _, err := orderByOverlap(ctx, tr, read, f.root, candidates, time.Now(), io.Discard); !errors.Is(err, context.Canceled) || len(tr.lookups) != 1 {
			t.Fatalf("lookup cancellation: %v, lookups %v", err, tr.lookups)
		}
	})
}

func TestPendingPROverlapExplanation(t *testing.T) {
	t.Parallel()
	f := newCLIFixture(t)
	match := f.createTouching(t, "docs/one.md", "docs/two.md")
	free := f.createTouching(t, "docs/free.md")
	first := f.createTouching(t, "docs/one.md")
	second := f.createTouching(t, "docs/two.md")
	tr := &pendingPRTracker{Tracker: f.tracker, upstream: pendingTestRepo, prs: make(map[int]*tracker.PullRequest)}
	editSelectionState(t, f, first, func(st *lease.IssueState) { tr.prs[92] = pendingTestLink(st, 92) })
	editSelectionState(t, f, second, func(st *lease.IssueState) { tr.prs[90] = pendingTestLink(st, 90) })
	ordered, scores, err := orderByOverlap(t.Context(), tr, f.manager.GetCurrentState, f.root, pendingTestIssues(t, f, match, free, first), time.Now(), io.Discard)
	if err != nil || ordered[0].Number != free {
		t.Fatalf("ranking: %v, %v", issueNumbers(ordered), err)
	}
	if scores[first].Score != 0 || len(scores[first].Issues) != 0 || len(scores[first].Deferred) != 1 {
		t.Fatalf("pending candidate should exclude its own writes: %+v", scores[first])
	}
	want := []pendingPRMatch{
		{IssueNumber: first, PRNumber: 92, Paths: []string{"docs/one.md"}},
		{IssueNumber: second, PRNumber: 90, Paths: []string{"docs/two.md"}},
	}
	for _, n := range []int{match, free} {
		got := scores[n]
		if n == free {
			for i := range want {
				want[i].DeferredCandidate = match
			}
		}
		if got.InFlight != 0 || !got.Complete || !reflect.DeepEqual(got.PRMatches, want) {
			t.Fatalf("issue #%d explanation: %+v", n, got)
		}
		for _, entry := range want {
			reason := fmt.Sprintf("PR #%d for issue #%d on %s", entry.PRNumber, entry.IssueNumber, entry.Paths[0])
			if n == free {
				reason = fmt.Sprintf("candidate #%d overlaps %s", match, reason)
			}
			if !strings.Contains(got.Reason, reason) {
				t.Fatalf("issue #%d missing %q: %s", n, reason, got.Reason)
			}
		}
	}
}

func TestPendingPROverlapReadOnly(t *testing.T) {
	t.Parallel()
	f := newCLIFixture(t)
	ctx := t.Context()
	parent, err := f.tracker.CreateIssue(ctx, "Parent", "", []string{tracker.ParentLabel})
	if err != nil {
		t.Fatal(err)
	}
	child := f.createTouching(t, "docs/shared.md")
	blocked := f.create(t, "agent")
	issue := pendingTestIssues(t, f, blocked)[0]
	wu, err := contract.ParseWorkUnitFromIssueWithRoot(blocked, issue.Title, issue.Body, f.root)
	if err != nil {
		t.Fatal(err)
	}
	wu.DependsOn = []int{child}
	wu.ExpectedWrites = []string{"docs/shared.md"}
	raw, err := yaml.Marshal(wu)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tracker.UpdateIssueBody(ctx, blocked, "```yaml\n"+string(raw)+"```\n"); err != nil {
		t.Fatal(err)
	}
	f.must(t, "issue", "approve", strconv.Itoa(blocked))

	tr := &pendingPRTracker{Tracker: f.tracker, upstream: pendingTestRepo, prs: make(map[int]*tracker.PullRequest), parents: map[int]int{child: parent.Number}}
	editSelectionState(t, f, child, func(st *lease.IssueState) {
		st.Lease.Status, st.Lease.Phase = "completed", "submitted"
		tr.prs[90] = pendingTestLink(st, 90)
	})
	if err := f.tracker.AddLabels(ctx, child, []string{"swarm:pr-open"}); err != nil {
		t.Fatal(err)
	}

	before := rootSnapshot(t, f.root)
	beforeIssues := pendingTestIssues(t, f, parent.Number, child, blocked)
	beforeDependency := f.manager.VerifyDependencies(ctx, wu)
	if !errors.Is(beforeDependency, lease.ErrDependenciesUnmet) {
		t.Fatalf("fixture should have an unmet dependency: %v", beforeDependency)
	}
	candidates := pendingTestIssues(t, f, blocked)
	_, scores, err := orderByOverlap(ctx, tr, f.manager.GetCurrentState, f.root, candidates, time.Now(), io.Discard)
	if err != nil || scores[blocked].Score != 1 || !slices.Equal(tr.lookups, []int{90}) {
		t.Fatalf("advisory read: %v, %+v, lookups %v", err, scores[blocked], tr.lookups)
	}
	afterDependency := f.manager.VerifyDependencies(ctx, wu)
	if !errors.Is(afterDependency, lease.ErrDependenciesUnmet) || afterDependency.Error() != beforeDependency.Error() ||
		!reflect.DeepEqual(beforeIssues, pendingTestIssues(t, f, parent.Number, child, blocked)) ||
		!reflect.DeepEqual(before, rootSnapshot(t, f.root)) {
		t.Fatal("advisory observation changed repository, issue, or dependency state")
	}
	got, diagnostics, err := pendingTestSelect(t, f, tr)
	if !errors.Is(err, errNoReadyWork) || got != nil || f.state(t, blocked).Lease.ClaimID != "" {
		t.Fatalf("selector admitted an unmet dependency: %+v, %v\n%s", got, err, diagnostics)
	}
}
