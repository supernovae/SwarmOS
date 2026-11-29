package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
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

func weeklyTestCommit(t *testing.T, root, parent string, st weeklyState, receipt bool) string {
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
	return strings.TrimSpace(gitfixture.Run(t, root, args...))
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
	if *report.Metrics[1].Count != 1 || *report.Metrics[1].Unknown != 1 || *report.Metrics[2].Count != 0 ||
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
