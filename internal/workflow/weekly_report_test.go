package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/testutil/gitfixture"
	"github.com/supernovae/swarmos/internal/tracker"
)

type weeklyEvidenceTracker struct {
	tracker.Tracker
	refs map[int]string
	prs  []*tracker.PullRequest
}

func (weeklyEvidenceTracker) BackendName() string  { return "github" }
func (weeklyEvidenceTracker) UpstreamRepo() string { return "octo/repo" }
func (weeklyEvidenceTracker) VerifyIssueIdentity(context.Context, tracker.InventoryBudget, int) error {
	return nil
}
func (tr weeklyEvidenceTracker) VisitStateRefs(_ context.Context, _ tracker.InventoryBudget, visit func(int, string) error) error {
	for _, n := range sortedWeeklyIDs(tr.refs) {
		if err := visit(n, tr.refs[n]); err != nil {
			return err
		}
	}
	return nil
}
func (tr weeklyEvidenceTracker) VisitPullRequests(_ context.Context, _ tracker.InventoryBudget, visit func(*tracker.PullRequest) error) error {
	for _, pr := range tr.prs {
		if err := visit(pr); err != nil {
			return err
		}
	}
	return nil
}

func weeklyTestDate(t *testing.T, s string) time.Time {
	t.Helper()
	value, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func weeklyTestState(n int) weeklyState {
	var st weeklyState
	st.Lease.IssueNumber = n
	st.Lease.ClaimID = fmt.Sprintf("claim-%d", n)
	st.Lease.Status = "active"
	st.Task, st.Policy = strings.Repeat("a", 64), strings.Repeat("b", 64)
	return st
}

func weeklyTestCommit(t *testing.T, root, parent string, st weeklyState, receipt bool, dates ...time.Time) string {
	t.Helper()
	raw := struct {
		weeklyState
		Artifacts []contract.Artifact `json:"artifacts,omitempty"`
	}{weeklyState: st}
	if receipt {
		raw.Artifacts = []contract.Artifact{{
			Version: 1, IssueNumber: st.Lease.IssueNumber, Type: contract.ArtifactImplementation,
			Producer: "swarm:checkpoint-reconciler", Verdict: "PASS", Body: "", CreatedAt: st.Recoveries[0].Date,
			Metadata: map[string]string{"head_sha": st.Head, "task_digest": st.Task, "policy_digest": st.Policy, "base_sha": st.BaseSHA,
				"content_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		}}
	}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	hash := gitfixture.Command(t, root, "hash-object", "-w", "--stdin")
	hash.Stdin = strings.NewReader(string(data))
	blob, err := hash.Output()
	if err != nil {
		t.Fatal(err)
	}
	mkTree := gitfixture.Command(t, root, "mktree")
	mkTree.Stdin = strings.NewReader("100644 blob " + strings.TrimSpace(string(blob)) + "\tstate.json\n")
	tree, err := mkTree.Output()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"commit-tree", strings.TrimSpace(string(tree)), "-m", "ledger"}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	cmd := gitfixture.Command(t, root, args...)
	if len(dates) > 0 {
		date := dates[0].Format(time.RFC3339)
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("create ledger commit: %v: %s", err, output)
	}
	return strings.TrimSpace(string(output))
}

func TestWeeklyReportWeek(t *testing.T) {
	root := gitfixture.Init(t, "", "--bare")
	start := weeklyTestDate(t, "2024-12-29T19:00:00-05:00")
	last := weeklyTestDate(t, "2025-01-06T00:59:59+01:00")
	end := weeklyTestDate(t, "2025-01-05T19:00:00-05:00")
	before := start.Add(-time.Second)
	tr := weeklyEvidenceTracker{refs: map[int]string{}}
	merged := weeklyTestState(1)
	parent := weeklyTestCommit(t, root, "", merged, false)
	merged.Runs = []contract.RoleRunTelemetry{*contract.NewRoleRunTelemetry("developer", "codex", before)}
	parent = weeklyTestCommit(t, root, parent, merged, false)
	merged.PR = 50
	merged.Runs = append(merged.Runs, *contract.NewRoleRunTelemetry("developer", "codex", start),
		*contract.NewRoleRunTelemetry("developer", "codex", last),
		*contract.NewRoleRunTelemetry("developer", "codex", end))
	tr.refs[1] = weeklyTestCommit(t, root, parent, merged, false)
	interrupted := weeklyTestState(2)
	parent = weeklyTestCommit(t, root, "", interrupted, false)
	interrupted.Lease.Status = "revoked"
	interrupted.Revocations = []weeklyRevocation{{interrupted.Lease.ClaimID, last}}
	tr.refs[2] = weeklyTestCommit(t, root, parent, interrupted, false)
	reconciled := weeklyTestState(3)
	reconciled.BaseSHA = strings.Repeat("c", 40)
	reconciled.Head = strings.Repeat("d", 40)
	reconciled.Recoveries = []weeklyRecovery{{reconciled.Head, last}}
	tr.refs[3] = weeklyTestCommit(t, root, "", reconciled, true)
	for i, date := range []*time.Time{&start, &before, &end, &last} {
		tr.prs = append(tr.prs, &tracker.PullRequest{Number: 50 + i, Merged: true, MergedAt: date, BaseRepo: "octo/repo"})
	}
	report, err := CollectWeeklyReport(t.Context(), root, tr, "octo/repo", start)
	if err != nil {
		t.Fatal(err)
	}
	if report.Start.Location() != time.UTC || !report.Start.Equal(start) || !report.End.Equal(end) {
		t.Fatal(report.Start, report.End)
	}
	want := [][3]int{{1, 2, 1}, {1, 3, 0}, {1, 3, 0}, {2, 2, 0}, {2, 2, 0}, {0, 2, 2}}
	for i, m := range report.Metrics {
		if got := [3]int{*m.Count, *m.Denominator, *m.Unknown}; got != want[i] {
			t.Errorf("%s got %v want %v", m.Name, got, want[i])
		}
		if m.Unit == "" || m.DenominatorUnit == "" {
			t.Error(m)
		}
	}
	if !slices.Contains(report.Coverage, "merged_pr_link_unavailable") {
		t.Fatal(report.Coverage)
	}
}

func TestWeeklyReportEvidenceGaps(t *testing.T) {
	root := gitfixture.Init(t, "", "--bare")
	start := weeklyTestDate(t, "2025-02-03T00:00:00Z")
	unknownSHA := strings.Repeat("f", 40)
	tr := weeklyEvidenceTracker{refs: map[int]string{3: unknownSHA}}
	st := weeklyTestState(1)
	parent := weeklyTestCommit(t, root, "", st, false)
	st.Lease.Status = "revoked"
	st.Revocations = []weeklyRevocation{{st.Lease.ClaimID, start}}
	parent = weeklyTestCommit(t, root, parent, st, false)
	st.PR = 7
	st.Lease.ClaimID = "successor"
	st.Lease.Status = "active"
	st.Head = strings.Repeat("d", 40)
	// A plain retained head and an unverified recovery projection do not count.
	st.Recoveries = []weeklyRecovery{{st.Head, start}}
	run := contract.NewRoleRunTelemetry("tester", "codex", start)
	run.FailureClass = "network"
	st.Runs = []contract.RoleRunTelemetry{*run, *contract.NewRoleRunTelemetry("tester", "codex", start.Add(time.Second))}
	tr.refs[1] = weeklyTestCommit(t, root, parent, st, false)
	expired := weeklyTestState(2)
	expired.Lease.Status = "expired"
	expired.Revocations = []weeklyRevocation{{ClaimID: expired.Lease.ClaimID}}
	ancestor := weeklyTestCommit(t, root, "", expired, false)
	tr.refs[2] = weeklyTestCommit(t, root, ancestor, expired, false)
	looseObject := func(sha string) string { return "objects/" + sha[:2] + "/" + sha[2:] }
	if err := os.Remove(filepath.Join(root, looseObject(ancestor))); err != nil {
		t.Fatal(err)
	}
	tr.prs = []*tracker.PullRequest{{Number: 7, Merged: true, MergedAt: &start, BaseRepo: "octo/repo"}}
	report, err := CollectWeeklyReport(t.Context(), root, tr, "octo/repo", start)
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"history_incomplete", "history_object_unavailable", "role_attribution_unknown"} {
		if !slices.Contains(report.Coverage, code) {
			t.Errorf("missing %s: %v", code, report.Coverage)
		}
	}
	if *report.Metrics[1].Count != 1 || *report.Metrics[1].Unknown != 1 || report.Metrics[2].Count != nil ||
		*report.Metrics[5].Count != 1 || *report.Metrics[5].Unknown != 1 {
		t.Fatal(report.Metrics)
	}
}

func TestWeeklyReportGroups(t *testing.T) {
	root := gitfixture.Init(t, "", "--bare")
	start := weeklyTestDate(t, "2025-02-03T00:00:00Z")
	tr := weeklyEvidenceTracker{refs: map[int]string{}}
	st := weeklyTestState(1)
	carried := contract.NewRoleRunTelemetry("planner", "private-harness", start)
	carried.ActualModel = contract.Label("private-selector")
	st.Runs = []contract.RoleRunTelemetry{*carried}
	parent := weeklyTestCommit(t, root, "", st, false)
	prior := contract.NewRoleRunTelemetry("developer", "codex", start.Add(-time.Hour))
	st.Runs = append(st.Runs, *prior)
	parent = weeklyTestCommit(t, root, parent, st, false)
	for i := range 5 {
		run := contract.NewRoleRunTelemetry("developer", "codex", start.Add(time.Duration(i)*time.Minute))
		run.ActualModel = contract.Label("gpt-5.2")
		st.Runs = append(st.Runs, *run)
	}
	st.Runs = append(st.Runs, *carried) // Same run across the two planner artifacts.
	parent = weeklyTestCommit(t, root, parent, st, false)
	st.Task, st.Policy = strings.Repeat("c", 64), strings.Repeat("d", 64)
	parent = weeklyTestCommit(t, root, parent, st, false)
	run := contract.NewRoleRunTelemetry("developer", "codex", start.Add(time.Hour))
	planner := contract.NewRoleRunTelemetry("planner", "claude", start)
	planner.ReplanCount = contract.Count(1)
	repair := contract.NewRoleRunTelemetry("developer", "codex", start.Add(2*time.Hour))
	repair.RepairAttempt = contract.Count(1)
	st.Runs = append(st.Runs, *run, *planner, *repair)
	tr.refs[1] = weeklyTestCommit(t, root, parent, st, false)
	report, err := CollectWeeklyReport(t.Context(), root, tr, "octo/repo", start)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Groups) != 4 || *report.Metrics[3].Count != 9 || *report.Metrics[4].Count != 7 ||
		!slices.Contains(report.ComparisonFactors, "Task mix spans 3 revision groups (includes unknown = true)") ||
		!slices.Contains(report.ComparisonFactors, "Role mix spans 2 roles") {
		t.Fatal(report)
	}
	for _, g := range report.Groups {
		if g.Denominator != 9 || g.SmallSample != (g.Count < 5) {
			t.Fatal(g)
		}
		switch g.Policy {
		case strings.Repeat("b", 64):
			if g.Count != 5 || g.Model != "gpt-5.2" {
				t.Fatal(g)
			}
		case strings.Repeat("d", 64):
			if g.Model != "unknown" {
				t.Fatal(g)
			}
		case "unknown":
			if g.Count != 1 || g.Harness != "unknown" || g.Model != "unknown" {
				t.Fatal(g)
			}
		default:
			t.Fatal(g)
		}
	}
}

type weeklyBudgetTracker struct {
	weeklyEvidenceTracker
	checked []int
}

func (tr *weeklyBudgetTracker) VerifyIssueIdentity(_ context.Context, _ tracker.InventoryBudget, number int) error {
	tr.checked = append(tr.checked, number)
	return nil
}

type weeklyFixtureTransport func(*http.Request) (*http.Response, error)

func (f weeklyFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type weeklyGitHubBudgetTracker struct {
	*tracker.GitHubTracker
	prBytes int64
}

func (tr *weeklyGitHubBudgetTracker) VisitPullRequests(ctx context.Context, b tracker.InventoryBudget, visit func(*tracker.PullRequest) error) error {
	input := b.Input
	b.Input = func(n int64) error {
		if err := input(n); err != nil {
			return err
		}
		tr.prBytes += n
		return nil
	}
	return tr.GitHubTracker.VisitPullRequests(ctx, b, visit)
}

func TestWeeklyReportPrioritizesSelectedWeek(t *testing.T) {
	root := gitfixture.Init(t, "", "--bare")
	start := weeklyTestDate(t, "2025-02-03T00:00:00Z")
	old := start.AddDate(-1, 0, 0)
	refs := map[int]string{}
	for _, n := range []int{1, 2} {
		stale := weeklyTestState(n)
		stale.BaseSHA = strings.Repeat("x", 1536<<10)
		for i := range 24 {
			refs[n] = weeklyTestCommit(t, root, refs[n], stale, false, old.Add(time.Duration(i)*time.Second))
		}
	}
	active := weeklyTestState(3)
	parent := weeklyTestCommit(t, root, "", active, false, old)
	active.Runs = []contract.RoleRunTelemetry{*contract.NewRoleRunTelemetry("developer", "codex", start.Add(-time.Hour))}
	parent = weeklyTestCommit(t, root, parent, active, false, old.Add(time.Minute))
	active.Runs = append(active.Runs, *contract.NewRoleRunTelemetry("developer", "codex", start))
	refs[3] = weeklyTestCommit(t, root, parent, active, false, start)
	merge := weeklyTestState(640)
	parent = weeklyTestCommit(t, root, "", merge, false, old)
	merge.PR = 641
	merge.Runs = []contract.RoleRunTelemetry{*contract.NewRoleRunTelemetry("tester", "codex", start)}
	refs[640] = weeklyTestCommit(t, root, parent, merge, false, start.AddDate(0, 0, 8))
	refs[700] = weeklyTestCommit(t, root, "", weeklyTestState(700), false, old)
	var checked []int
	const repo = "/repos/octo/repo"
	transport := weeklyFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Host != "api.github.com" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		var payload any
		switch req.URL.Path {
		case repo + "/pulls":
			payload = []any{map[string]any{
				"number": 641, "state": "closed", "merged_at": start,
				"base": map[string]any{"repo": map[string]string{"full_name": "octo/repo"}},
			}}
		case repo + "/git/matching-refs/heads/swarm-state/":
			rows := []any{}
			for _, n := range sortedWeeklyIDs(refs) {
				rows = append(rows, map[string]any{
					"ref":    fmt.Sprintf("refs/heads/swarm-state/issue-%d", n),
					"object": map[string]string{"sha": refs[n], "type": "commit"},
				})
			}
			payload = rows
		case repo + "/git/matching-refs/swarm/state/":
			payload = []any{}
		default:
			suffix, ok := strings.CutPrefix(req.URL.Path, repo+"/issues/")
			n, err := strconv.Atoi(suffix)
			if !ok || err != nil || refs[n] == "" {
				t.Fatalf("unexpected request %s", req.URL)
			}
			checked = append(checked, n)
			payload = map[string]int{"number": n}
		}
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(rec).Encode(payload); err != nil {
			t.Fatal(err)
		}
		return rec.Result(), nil
	})
	github, err := tracker.NewGitHubTrackerWithTransport("octo", "repo", "fixture", transport)
	if err != nil {
		t.Fatal(err)
	}
	tr := &weeklyGitHubBudgetTracker{GitHubTracker: github}

	report, err := CollectWeeklyReport(t.Context(), root, tr, "octo/repo", start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("PR fixture charged %d bytes, leaving %d bytes before ledger reads", tr.prBytes, coordination.InventoryInputLimit-tr.prBytes)
	for i, want := range map[int]int{0: 1, 3: 2, 4: 1} {
		metric := report.Metrics[i]
		if metric.Count == nil || *metric.Count != want {
			t.Errorf("%s = %v, want %d; coverage %v", metric.Name, metric.Count, want, report.Coverage)
		}
	}
	var references []string
	for _, ref := range report.References {
		references = append(references, fmt.Sprintf("%s/%d", ref.Kind, ref.Number))
	}
	if !slices.Equal(references, []string{"issue/3", "issue/640", "pr/641"}) {
		t.Error(references)
	}
	for _, group := range report.Groups {
		if group.Policy != active.Policy {
			t.Error("lost adjacent run attribution", group)
		}
	}
	if !slices.Contains(report.Coverage, "input_budget_exhausted") ||
		!slices.Equal(checked, []int{3, 640, 1, 2}) ||
		slices.Contains(report.Coverage, "issue_identity_unavailable") || slices.Contains(report.Coverage, "pr_inventory_incomplete") {
		t.Errorf("coverage %v, issue checks %v", report.Coverage, checked)
	}
}

func TestWeeklyReportRevisionLimits(t *testing.T) {
	root := gitfixture.Init(t, "", "--bare")
	start := weeklyTestDate(t, "2025-02-03T00:00:00Z")
	st := weeklyTestState(1)
	st.Runs = []contract.RoleRunTelemetry{*contract.NewRoleRunTelemetry("developer", "codex", start)}
	rootCommit := weeklyTestCommit(t, root, "", st, false, start)
	tip := rootCommit
	st.Runs = nil
	for i := range weeklyRevisions {
		tip = weeklyTestCommit(t, root, tip, st, false, start.Add(time.Duration(i)*time.Second))
	}
	tr := weeklyEvidenceTracker{refs: map[int]string{1: tip}}
	perIssue, err := CollectWeeklyReport(t.Context(), root, tr, "octo/repo", start)
	if err != nil || !slices.Contains(perIssue.Coverage, "history_incomplete") ||
		slices.Contains(perIssue.Coverage, "state_revision_limit") || perIssue.Metrics[3].Count != nil {
		t.Fatal(perIssue, err)
	}
	tr.refs[1] = weeklyTestCommit(t, root, rootCommit, st, false, start)
	for i := 2; i <= weeklyRecords; i++ {
		tr.refs[i] = strings.Repeat("f", 40)
	}
	global, err := CollectWeeklyReport(t.Context(), root, tr, "octo/repo", start)
	if err != nil || !slices.Contains(global.Coverage, "state_revision_limit") ||
		global.Metrics[3].Count != nil || global.Metrics[2].Denominator == nil || *global.Metrics[2].Denominator != 1 {
		t.Fatal(global, err)
	}
}

func TestWeeklyReportStopsAfterInputRefusal(t *testing.T) {
	root := gitfixture.Init(t, "", "--bare")
	start := weeklyTestDate(t, "2025-02-03T00:00:00Z")
	tr := &weeklyBudgetTracker{weeklyEvidenceTracker: weeklyEvidenceTracker{refs: map[int]string{}}}
	for n := 1; n <= 2; n++ {
		tr.refs[n] = weeklyTestCommit(t, root, "", weeklyTestState(n), false, start)
	}
	refused := false
	charged := 0
	reserve := func(n int64) error {
		if n > 0 {
			charged++
			if refused {
				t.Fatal("another object read after refusal")
			}
			refused = charged == 4 // Two headers, a state read allowance, and the state bytes.
		}
		if refused {
			return tracker.ErrInventoryLimit
		}
		return nil
	}
	c := weeklyCollection{report: WeeklyReport{Start: start, End: start.AddDate(0, 0, 7)}, coverage: map[string]bool{}, verified: map[int]bool{}}
	b := tracker.InventoryBudget{Reserve: reserve}
	c.readGitHub(t.Context(), root, tr, b, reserve)
	if !refused || !slices.Equal(tr.checked, []int{1}) || c.coverage["issue_identity_unavailable"] {
		t.Fatal("collector continued after budget refusal", tr.checked, c.coverage)
	}
}
