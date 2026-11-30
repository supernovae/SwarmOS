package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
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

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/testutil/gitfixture"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workflow"
)

const privateWeekly = "weekly-private-canary"

func weeklyConfig(backend string) []byte {
	return []byte("version: 1\ntracker: " + backend + "\ndefault_agent: mock\ndefault_gate: none\nagents:\n  mock: {binary: mock}\nlease:\n  duration: 1h\nsecurity:\n  require_ready_label: true\n  ready_label: ready\n")
}

type weeklyTransport func(*http.Request) (*http.Response, error)

func (f weeklyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func weeklyWrite(t *testing.T, root, name string, data any) {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	raw, ok := data.([]byte)
	if !ok {
		var err error
		raw, err = json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func weeklyTree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			files[path] = "dir"
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[path] = fmt.Sprintf("%x", sha256.Sum256(raw))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func weeklyRunCLI(t *testing.T, root string, tr tracker.Tracker, args ...string) (string, error) {
	t.Helper()
	opts := &RootOptions{UpstreamRemote: "origin"}
	if tr != nil {
		opts.githubTrackerFunc = func(slug string) (tracker.Tracker, error) {
			if slug != "octo/swarm" {
				t.Errorf("unexpected resolved slug")
			}
			return tr, nil
		}
	}
	cmd := newRootCmdWithOptions(opts)
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"--root", root, "repo", "weekly-report"}, args...))
	err := cmd.ExecuteContext(t.Context())
	if strings.Contains(out.String()+stderr.String()+fmt.Sprint(err), privateWeekly) {
		t.Fatal("report emitted private fixture data")
	}
	if stderr.Len() > 0 {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}
	return out.String(), err
}

func TestWeeklyReportUnavailableWorktreeGitPointer(t *testing.T) {
	checkout := filepath.Join(t.TempDir(), privateWeekly)
	root := filepath.Join(checkout, ".swarm", "worktrees", "issue-622")
	pointer := filepath.Join(checkout, "missing-git-metadata")
	weeklyWrite(t, root, ".git", []byte("gitdir: "+pointer+"\n"))
	before := weeklyTree(t, checkout)

	for _, format := range []struct {
		name string
		args []string
	}{
		{name: "markdown"},
		{name: "json", args: []string{"--json"}},
	} {
		t.Run(format.name, func(t *testing.T) {
			output, err := weeklyRunCLI(t, root, nil, append([]string{"--week", "2024-12-30"}, format.args...)...)
			if err == nil || !strings.Contains(err.Error(), "main checkout") || !strings.Contains(err.Error(), "--root") {
				t.Fatalf("expected main checkout guidance, got %v", err)
			}
			if output != "" {
				t.Fatal("setup failure emitted report output")
			}
			if after := weeklyTree(t, checkout); !reflect.DeepEqual(before, after) {
				t.Fatal("setup failure changed the checkout")
			}
		})
	}
}

func TestWeeklyReportInvalidTrackerConfig(t *testing.T) {
	root := filepath.Join(t.TempDir(), privateWeekly)
	weeklyWrite(t, root, ".swarm/config.yaml", []byte("tracker: "+root+"\n"))
	output, err := weeklyRunCLI(t, root, nil, "--week", "2024-12-30")
	if err == nil || !strings.Contains(err.Error(), "Check the tracker in .swarm/config.yaml") {
		t.Fatalf("expected tracker configuration guidance, got %v", err)
	}
	if output != "" {
		t.Fatal("setup failure emitted report output")
	}
}

func weeklyTime(t *testing.T, value string) time.Time {
	t.Helper()
	stamp, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return stamp
}

func weeklyDecode(t *testing.T, text string) workflow.WeeklyReport {
	t.Helper()
	var report workflow.WeeklyReport
	if err := json.Unmarshal([]byte(text), &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func weeklyMetricRows(t *testing.T, md string) map[string][]string {
	t.Helper()
	rows := map[string][]string{}
	for _, line := range strings.Split(md, "\n") {
		fields := strings.Split(line, " | ")
		if len(fields) == 6 && fields[0] != "Observation" && fields[0] != "---" {
			rows[fields[0]] = fields[1:]
		}
	}
	if len(rows) != 6 {
		t.Fatalf("unexpected metric rows: %v", rows)
	}
	return rows
}

func weeklyLocalFixture(t *testing.T, root string) {
	t.Helper()
	weeklyWrite(t, root, ".swarm/config.yaml", weeklyConfig("local"))
	date := weeklyTime(t, "2025-01-02T00:00:00Z")
	state := lease.IssueState{Lease: contract.Lease{IssueNumber: 1, Owner: privateWeekly, NodeID: privateWeekly}, PRNumber: 7,
		RoleRuns: []contract.RoleRunTelemetry{*contract.NewRoleRunTelemetry("developer", "codex", date)}}
	weeklyWrite(t, root, ".swarm/coordination/issue-1.json", state)
	weeklyWrite(t, root, ".swarm/local-tracker/state.json", map[string]any{
		"issues":        map[int]tracker.Issue{1: {Number: 1, Body: privateWeekly, HTMLURL: privateWeekly}},
		"pull_requests": map[int]tracker.PullRequest{7: {Number: 7, IssueNumber: 1, Merged: true, MergedAt: &date, HTMLURL: privateWeekly}},
	})
}

func TestWeeklyReportLocalReadOnly(t *testing.T) {
	root := filepath.Join(t.TempDir(), privateWeekly)
	weeklyLocalFixture(t, root)
	t.Setenv("SWARM_GITHUB_TOKEN_COMMAND", filepath.Join(root, privateWeekly))
	before := weeklyTree(t, root)
	md, err := weeklyRunCLI(t, root, nil, "--week", "2024-12-30")
	if err != nil {
		t.Fatal(err)
	}
	output, err := weeklyRunCLI(t, root, nil, "--week", "2024-12-30", "--json")
	if err != nil {
		t.Fatal(err)
	}
	report := weeklyDecode(t, output)
	var raw struct{ Metrics []map[string]json.RawMessage }
	if err := json.Unmarshal([]byte(output), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw.Metrics[1]["count"]) != "null" || string(raw.Metrics[1]["denominator"]) != "null" {
		t.Fatal(output)
	}
	rows := weeklyMetricRows(t, md)
	if row := rows["Interruptions without a PR"]; row[1] != "Not observable" || row[2] != "Not observable" {
		t.Fatal(row)
	}
	if row := rows["Verified merges"]; row[1] != "1" || row[2] != "1" || *report.Metrics[0].Count != 1 || *report.Metrics[0].Denominator != 1 {
		t.Fatal(row, report.Metrics[0])
	}
	if !strings.Contains(md, "local_revocations_unavailable") || !strings.Contains(output, "local_revocations_unavailable") ||
		!strings.Contains(md, "swarm issue status 1") || !strings.Contains(md, "swarm pr status 7") ||
		len(report.References) != 2 || report.References[0].URL != "" || report.References[1].URL != "" {
		t.Fatal(md, output)
	}
	if !reflect.DeepEqual(before, weeklyTree(t, root)) {
		t.Fatal("report modified the fixture")
	}
}

func TestWeeklyReportDatesAndMissingStore(t *testing.T) {
	root := t.TempDir()
	weeklyWrite(t, root, ".swarm/config.yaml", weeklyConfig("local"))
	before := weeklyTree(t, root)
	help, err := weeklyRunCLI(t, root, nil, "--help")
	if err != nil || !strings.Contains(help, "weekly-report --week YYYY-MM-DD") || !strings.Contains(help, "--json") {
		t.Fatal(help, err)
	}
	for _, date := range []string{"", "2024-2-01", "2025-02-30", "2025-01-01", "0000-01-03", "2024-12-30T00:00:00Z"} {
		if _, err := weeklyRunCLI(t, root, nil, "--week", date); err == nil {
			t.Fatalf("accepted %q", date)
		}
	}
	if _, err := weeklyRunCLI(t, root, nil, "--week", "2024-12-30", "extra"); err == nil {
		t.Fatal("accepted positional argument")
	}
	output, err := weeklyRunCLI(t, root, nil, "--week", "2024-12-30", "--json")
	if err != nil {
		t.Fatal(err)
	}
	report := weeklyDecode(t, output)
	if report.Start.Format(time.RFC3339) != "2024-12-30T00:00:00Z" ||
		report.End.Format(time.RFC3339) != "2025-01-06T00:00:00Z" ||
		!strings.Contains(output, "state_inventory_incomplete") || !reflect.DeepEqual(before, weeklyTree(t, root)) {
		t.Fatal(output)
	}
}

func weeklyGitHubFixture(t *testing.T, coverage ...string) (string, tracker.Tracker, *[]string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := filepath.Join(t.TempDir(), privateWeekly)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	gitfixture.Init(t, root)
	gitfixture.Run(t, root, "remote", "add", "origin", "https://github.com/octo/swarm.git")
	weeklyWrite(t, root, ".swarm/config.yaml", weeklyConfig("github"))
	start := weeklyTime(t, "2024-12-29T19:00:00-05:00")
	last := weeklyTime(t, "2025-01-06T00:59:59+01:00")
	policy, task, head := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 40)
	bodies := map[int]string{}
	parents := map[int]string{}
	commit := func(st lease.IssueState) string {
		weeklyWrite(t, root, "state.json", st)
		gitfixture.Run(t, root, "add", "state.json")
		tree := strings.TrimSpace(gitfixture.Run(t, root, "write-tree"))
		args := []string{"commit-tree", tree, "-m", "state"}
		number := st.Lease.IssueNumber
		if parents[number] != "" {
			args = append(args, "-p", parents[number])
		}
		sha := strings.TrimSpace(gitfixture.Run(t, root, args...))
		parents[number] = sha
		return sha
	}
	base := func(n int) lease.IssueState {
		return lease.IssueState{
			Lease:        contract.Lease{IssueNumber: n, ClaimID: fmt.Sprint(n), Status: "active", Owner: privateWeekly, NodeID: privateWeekly},
			PolicyDigest: policy, TaskDigest: task, BaseSHA: head, PRURL: privateWeekly}
	}
	issue := base(1)
	commit(issue)
	first := *contract.NewRoleRunTelemetry("developer", "codex", start.Add(-time.Second))
	issue.RoleRuns = append(issue.RoleRuns, first)
	commit(issue)
	run := *contract.NewRoleRunTelemetry("developer", "codex", start)
	run.ActualModel = contract.Label("gpt-5.2")
	run.Effort = contract.Label(privateWeekly)
	issue.RoleRuns = append(issue.RoleRuns, run)
	issue.Attestations = []contract.RoleAttestation{{Role: "developer", Model: "gpt-4", ModelSource: "configured", Agent: privateWeekly}}
	issue.PRNumber = 7
	bodies[1] = commit(issue)
	issue = base(2)
	commit(issue)
	issue.Lease.Status = "revoked"
	issue.ClaimRevocations = []lease.ClaimRevocation{{ClaimID: "2", RevokedAt: last, Owner: privateWeekly, Reason: privateWeekly}}
	bodies[2] = commit(issue)
	issue = base(3)
	commit(issue)
	issue.HeadSHA = head
	issue.Artifacts = []contract.Artifact{{Version: 1, IssueNumber: 3, Type: contract.ArtifactImplementation, Producer: "swarm:checkpoint-reconciler",
		Verdict: "PASS", CreatedAt: last, Body: privateWeekly, Metadata: map[string]string{"task_digest": task, "policy_digest": policy,
			"base_sha": head, "head_sha": head, "content_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(privateWeekly)))}}}
	bodies[3] = commit(issue)
	issue = base(4)
	issue.PRNumber = 9 // tracker base mismatch
	bodies[4] = commit(issue)
	issue = base(5)
	issue.PRNumber = 10 // issue identity lookup mismatch
	bodies[5] = commit(issue)
	bodies[6] = strings.Repeat("f", 40)

	mode := ""
	if len(coverage) > 0 {
		mode = coverage[0]
	}
	if mode == "history_incomplete" {
		for range 32 {
			bodies[4] = commit(base(4))
		}
	}

	var calls []string
	transport := weeklyTransport(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.Path+"?"+req.URL.RawQuery)
		if req.Method != http.MethodGet || req.URL.Host != "api.github.com" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
		}
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		var payload any
		switch req.URL.Path {
		case "/repos/octo/swarm/git/matching-refs/heads/swarm-state/":
			refs := []any{}
			numbers := []int{1, 2, 4, 5, 6}
			if mode != "" {
				numbers = []int{4}
				if mode == "ledger unavailable" {
					numbers = []int{6}
				}
			}
			for _, n := range numbers {
				refs = append(refs, map[string]any{"ref": fmt.Sprintf("refs/heads/swarm-state/issue-%d", n), "object": map[string]string{"sha": bodies[n], "type": "commit"}})
			}
			payload = refs
		case "/repos/octo/swarm/git/matching-refs/swarm/state/":
			payload = []any{}
			if mode == "" {
				payload = []any{map[string]any{"ref": "refs/swarm/state/issue-3", "object": map[string]string{"sha": bodies[3], "type": "commit"}}}
			}
		case "/repos/octo/swarm/issues/1", "/repos/octo/swarm/issues/2", "/repos/octo/swarm/issues/3", "/repos/octo/swarm/issues/4", "/repos/octo/swarm/issues/5":
			number, _ := strconv.Atoi(filepath.Base(req.URL.Path))
			if number == 5 {
				number = 6
			}
			payload = map[string]any{"number": number, "body": privateWeekly, "url": privateWeekly}
		case "/repos/octo/swarm/issues/6":
			rec.WriteHeader(http.StatusNotFound)
			payload = map[string]string{"message": privateWeekly}
		case "/repos/octo/swarm/pulls":
			if mode != "" {
				payload = []any{}
				if mode == "PR unavailable" {
					rec.WriteHeader(http.StatusNotFound)
					payload = map[string]string{"message": privateWeekly}
				}
				break
			}
			if req.URL.Query().Get("sort") != "updated" {
				t.Errorf("unexpected sort %s", req.URL)
			}
			pr := func(n int, date *time.Time, repo string) map[string]any {
				return map[string]any{"number": n, "state": "closed",
					"updated_at": last.Add(time.Hour), "merged_at": date, "base": map[string]any{"repo": map[string]string{"full_name": repo}},
					"body": "Closes #1 " + privateWeekly, "html_url": privateWeekly}
			}
			end := last.Add(time.Second)
			before := start.Add(-time.Second)
			switch req.URL.Query().Get("page") {
			case "1":
				rows := []any{pr(8, &last, "octo/swarm"), pr(9, &last, "other/repo"), pr(10, &last, "octo/swarm"), pr(11, &end, "octo/swarm"), pr(12, &before, "octo/swarm")}
				for n := 100; len(rows) < 100; n++ {
					rows = append(rows, pr(n, nil, "octo/swarm"))
				}
				payload = rows
			case "2":
				payload = []any{pr(7, &start, "octo/swarm")}
			default:
				t.Errorf("unexpected page %s", req.URL)
			}
		default:
			t.Errorf("unexpected API path %s", req.URL.Path)
			rec.WriteHeader(http.StatusNotFound)
			payload = map[string]string{"message": privateWeekly}
		}
		if err := json.NewEncoder(rec).Encode(payload); err != nil {
			t.Fatal(err)
		}
		response := rec.Result()
		response.Request = req
		return response, nil
	})
	tr, err := tracker.NewGitHubTrackerWithTransport("octo", "swarm", "fixture", transport)
	if err != nil {
		t.Fatal(err)
	}
	return root, tr, &calls
}

func TestWeeklyReportGitHubReadOnly(t *testing.T) {
	root, tr, calls := weeklyGitHubFixture(t)
	before := weeklyTree(t, root)
	for _, format := range [][]string{nil, {"--json"}} {
		output, err := weeklyRunCLI(t, root, tr, append([]string{"--week", "2024-12-30"}, format...)...)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"https://github.com/octo/swarm/issues/2", "https://github.com/octo/swarm/pull/7", "swarm issue status 2", "swarm pr status 7", "issue_identity_unavailable"} {
			if !strings.Contains(output, want) {
				t.Fatalf("missing %s: %s", want, output)
			}
		}
		for _, forbidden := range []string{"pull/8", "pull/9", "pull/10", "issues/5", "history_incomplete", "gpt-4"} {
			if strings.Contains(output, forbidden) {
				t.Fatalf("unexpected %s: %s", forbidden, output)
			}
		}
	}
	if len(*calls) != 18 || !reflect.DeepEqual(before, weeklyTree(t, root)) {
		t.Fatal(*calls, "report changed checkout or made unexpected requests")
	}
}

func TestWeeklyReportFormats(t *testing.T) {
	root, tr, _ := weeklyGitHubFixture(t)
	md, err := weeklyRunCLI(t, root, tr, "--week", "2024-12-30")
	if err != nil {
		t.Fatal(err)
	}
	output, err := weeklyRunCLI(t, root, tr, "--week", "2024-12-30", "--json")
	if err != nil {
		t.Fatal(err)
	}
	report := weeklyDecode(t, output)
	if report.Start.Format(time.RFC3339) != "2024-12-30T00:00:00Z" || report.End.Format(time.RFC3339) != "2025-01-06T00:00:00Z" ||
		!strings.Contains(md, "2024-12-30T00:00:00Z | 2025-01-06T00:00:00Z") {
		t.Fatal(md, output)
	}
	rows := weeklyMetricRows(t, md)
	want := [][3]string{{"1", "3", "2"}, {"1", "4", "Not observable"}, {"1", "4", "Not observable"}, {"1", "1", "Not observable"}, {"1", "1", "Not observable"}, {"Not observable", "1", "1"}}
	for i, m := range report.Metrics {
		values := [3]string{weeklyTestValue(m.Count), weeklyTestValue(m.Denominator), weeklyTestValue(m.Unknown)}
		row := []string{m.Unit, values[0], values[1], m.DenominatorUnit, values[2]}
		if values != want[i] || !reflect.DeepEqual(row, rows[m.Name]) {
			t.Fatalf("metric %#v (%v) and row %v", m, values, rows[m.Name])
		}
	}
	for _, code := range report.Coverage {
		if !strings.Contains(md, "- "+code+"\n") {
			t.Fatal(code)
		}
	}
	if len(report.Groups) != 1 || report.Groups[0].Model != "gpt-5.2" || !report.Groups[0].SmallSample {
		t.Fatal(output)
	}
	group := report.Groups[0]
	row := fmt.Sprintf("%s | %s | %s | %s | %d | %d | %t", group.Role, group.Harness, group.Model, group.Policy, group.Count, group.Denominator, group.SmallSample)
	if !strings.Contains(md, "\n"+row+"\n") {
		t.Fatal(md)
	}
}

func weeklyTestValue(n *int) string {
	if n == nil {
		return "Not observable"
	}
	return strconv.Itoa(*n)
}

func TestWeeklyReportEmptyFormats(t *testing.T) {
	for _, tc := range []struct {
		mode, code   string
		merges, runs string
	}{
		{"complete", "", "0", "0"},
		{"PR unavailable", "pr_inventory_incomplete", "Not observable", "0"},
		{"ledger unavailable", "history_object_unavailable", "Not observable", "Not observable"},
		{"history_incomplete", "history_incomplete", "Not observable", "Not observable"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			root, tr, _ := weeklyGitHubFixture(t, tc.mode)
			before := weeklyTree(t, root)
			md, err := weeklyRunCLI(t, root, tr, "--week", "2024-12-30")
			if err != nil {
				t.Fatal(err)
			}
			output, err := weeklyRunCLI(t, root, tr, "--week", "2024-12-30", "--json")
			if err != nil {
				t.Fatal(err)
			}
			report := weeklyDecode(t, output)
			rows := weeklyMetricRows(t, md)
			for _, metric := range []struct {
				index int
				want  string
			}{{0, tc.merges}, {3, tc.runs}} {
				m := report.Metrics[metric.index]
				if got := weeklyTestValue(m.Count); got != metric.want || rows[m.Name][1] != metric.want {
					t.Errorf("%s count in JSON = %s, Markdown = %v, want %s", m.Name, got, rows[m.Name], metric.want)
				}
			}
			if tc.code == "" {
				if len(report.Coverage) != 0 {
					t.Fatal(report.Coverage)
				}
			} else if !slices.Contains(report.Coverage, tc.code) || !strings.Contains(md, "- "+tc.code+"\n") {
				t.Fatal(md, output)
			}
			if !reflect.DeepEqual(before, weeklyTree(t, root)) {
				t.Fatal("report changed checkout")
			}
		})
	}
}

// The review command consumes real JSON from the same local report fixture.
func TestRepoReviewLessonReadOnly(t *testing.T) {
	for _, statDirty := range []bool{false, true} {
		name := "clean index"
		if statDirty {
			name = "stat-dirty index"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_OPTIONAL_LOCKS", "1")
			root := gitfixture.Init(t, "")
			weeklyLocalFixture(t, root)
			const lesson = "- Personal accounts cannot use parents."
			const replacement = "Personal accounts can use labelled parents."
			const other = ".swarm/rules/custom.md"
			weeklyWrite(t, root, ".gitignore", []byte("/.swarm/coordination/\n/.swarm/local-tracker/\n"))
			weeklyWrite(t, root, workflow.LessonsRulePath, []byte(lesson+"\n"))
			weeklyWrite(t, root, other, []byte("- Keep custom rule.\n"))
			otherPath := filepath.Join(root, other)
			fixed := time.Unix(1700000000, 0)
			if err := os.Chtimes(otherPath, fixed, fixed); err != nil {
				t.Fatal(err)
			}
			gitfixture.Run(t, root, "add", ".")
			base := gitfixture.Commit(t, root, "review base")
			t.Setenv("SWARM_GITHUB_TOKEN_COMMAND", filepath.Join(root, privateWeekly))
			reportJSON, err := weeklyRunCLI(t, root, nil, "--week", "2024-12-30", "--json")
			if err != nil {
				t.Fatal(err)
			}
			request := workflow.LessonReviewRequest{
				Owner: "lesson-maintainer", Base: base, Line: 1, Text: lesson, Decision: "replace", Replacement: replacement,
				Rationale:     "The fixture documents the narrower current behavior.",
				Retrospective: weeklyDecode(t, reportJSON),
				Outcomes:      []workflow.LessonOutcomeCitation{{Kind: "pr", Number: 7, Position: "challenge", Note: "No browser outcome."}},
				Sources:       []workflow.LessonSourceCitation{{Commit: base, Path: other, Line: 1, Position: "support", Note: "Fixture source."}},
			}
			scratch := t.TempDir()
			weeklyWrite(t, scratch, "request.json", request)
			run := func(args ...string) (string, string, error) {
				t.Helper()
				cmd := newRootCmdWithOptions(&RootOptions{})
				var stdout, stderr bytes.Buffer
				cmd.SetOut(&stdout)
				cmd.SetErr(&stderr)
				cmd.SetArgs(append([]string{"--root", root, "repo", "review-lesson"}, args...))
				err := cmd.Execute()
				return stdout.String(), stderr.String(), err
			}
			if help, _, err := run("--help"); err != nil || !strings.Contains(help, "Path to a JSON request file") ||
				!strings.Contains(help, "Path to a saved JSON proposal file") ||
				!strings.Contains(help, "--json") || !strings.Contains(help, "result and patch when rechecking") {
				t.Fatal(help, err)
			}
			if statDirty {
				before, err := os.Stat(otherPath)
				if err != nil {
					t.Fatal(err)
				}
				sameBytes := []byte("- Keep custom rule.\n")
				weeklyWrite(t, root, other, sameBytes)
				later := fixed.Add(5 * time.Minute)
				if err := os.Chtimes(otherPath, later, later); err != nil {
					t.Fatal(err)
				}
				after, err := os.Stat(otherPath)
				if err != nil || before.ModTime().Equal(after.ModTime()) {
					t.Fatal(after, err)
				}
				got, err := os.ReadFile(otherPath)
				if err != nil || !bytes.Equal(got, sameBytes) {
					t.Fatal(got, err)
				}
			}
			indexBytes := func() []byte {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(root, ".git", "index"))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			if status := gitfixture.Run(t, root, "--no-optional-locks", "status", "--porcelain", "--", ".swarm"); status != "" {
				t.Fatal(status)
			}
			beforeTree := weeklyTree(t, root)
			assertPrivate := func(out, diagnostic string) {
				t.Helper()
				for _, private := range []string{privateWeekly, root, scratch} {
					if strings.Contains(out, private) || strings.Contains(diagnostic, private) {
						t.Fatal("review output exposed private data")
					}
				}
			}
			runReadOnly := func(args ...string) (string, string) {
				t.Helper()
				beforeIndex := indexBytes()
				out, diagnostic, err := run(args...)
				if err != nil || !bytes.Equal(beforeIndex, indexBytes()) {
					t.Fatalf("%v changed the index or failed: %s %v", args, diagnostic, err)
				}
				if !reflect.DeepEqual(beforeTree, weeklyTree(t, root)) {
					t.Fatal("review changed checkout, refs, index or local state")
				}
				assertPrivate(out, diagnostic)
				return out, diagnostic
			}
			requestPath := filepath.Join(scratch, "request.json")
			defaultPreview, defaultDiagnostic := runReadOnly("--request", requestPath)
			jsonOut, diagnostic := runReadOnly("--request", requestPath, "--json")
			if jsonOut != defaultPreview || diagnostic != "" || defaultDiagnostic != "" {
				t.Fatal("preview output changed with --json")
			}
			var proposal workflow.LessonReviewProposal
			if err := json.Unmarshal([]byte(jsonOut), &proposal); err != nil {
				t.Fatal(err)
			}
			if proposal.Path != workflow.LessonsRulePath || proposal.Request.Owner != request.Owner ||
				proposal.Request.Base != base || !proposal.Request.Retrospective.Start.Equal(request.Retrospective.Start) ||
				!proposal.Request.Retrospective.End.Equal(request.Retrospective.End) ||
				len(proposal.SourceExcerpts) != 1 || len(proposal.References) != 1 ||
				proposal.SourceExcerpts[0].LessonSourceCitation != request.Sources[0] ||
				proposal.SourceExcerpts[0].Excerpt != "- Keep custom rule." ||
				!reflect.DeepEqual(proposal.Request.Outcomes, request.Outcomes) {
				t.Fatalf("preview = %+v", proposal)
			}
			// Compare encoded metrics so that omitted values, nulls, and numeric zeros stay distinct.
			type reportEvidence struct {
				Metrics  []map[string]json.RawMessage
				Coverage []string
			}
			var original reportEvidence
			var emitted struct {
				Request struct{ Retrospective reportEvidence }
			}
			if err := json.Unmarshal([]byte(reportJSON), &original); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(jsonOut), &emitted); err != nil {
				t.Fatal(err)
			}
			if got := emitted.Request.Retrospective; !reflect.DeepEqual(got, original) {
				t.Fatalf("preview changed weekly report metrics or coverage: %s", jsonOut)
			}
			weeklyWrite(t, scratch, "proposal.json", []byte(jsonOut))
			proposalPath := filepath.Join(scratch, "proposal.json")
			patch, diagnostic := runReadOnly("--check", proposalPath)
			if patch == "" || patch != proposal.Patch {
				t.Fatal("default check did not emit the expected patch")
			}
			if out, stderr := runReadOnly("--check", proposalPath, "--json=false"); out != patch || stderr != diagnostic {
				t.Fatal("--json=false changed the default streams")
			}
			for _, expected := range []string{request.Owner, base, workflow.LessonsRulePath, "2024-12-30", "2025-01-06", "pr #7", other} {
				if !strings.Contains(diagnostic, expected) {
					t.Fatalf("missing %q in %s", expected, diagnostic)
				}
			}
			assertRechecked := func(out, stderr, status, patch string) {
				t.Helper()
				var got workflow.LessonReviewProposal
				if err := json.Unmarshal([]byte(out), &got); err != nil || stderr != "" {
					t.Fatalf("expected one JSON proposal and quiet stderr: %v %s", err, stderr)
				}
				want := proposal
				want.Status, want.Patch = status, patch
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("unexpected rechecked proposal: %s", out)
				}
			}
			out, stderr := runReadOnly("--check", proposalPath, "--json")
			assertRechecked(out, stderr, "pending", patch)
			tampered := proposal
			tampered.Patch = "unverified saved patch"
			weeklyWrite(t, scratch, "proposal.json", tampered)
			out, stderr = runReadOnly("--check", proposalPath, "--json")
			assertRechecked(out, stderr, "pending", patch)
			if statDirty {
				beforeIndex := indexBytes()
				if status := gitfixture.Run(t, root, "status", "--porcelain", "--", ".swarm"); status != "" ||
					bytes.Equal(beforeIndex, indexBytes()) {
					t.Fatal("plain status did not refresh the index of this clean fixture", status)
				}
			}
			apply := gitfixture.Command(t, root, "apply", "--index")
			apply.Stdin = strings.NewReader(patch)
			if out, err := apply.CombinedOutput(); err != nil {
				t.Fatalf("apply reviewed patch: %v: %s", err, out)
			}
			got, err := os.ReadFile(filepath.Join(root, workflow.LessonsRulePath))
			if err != nil || string(got) != "- "+replacement+"\n" {
				t.Fatal(string(got), err)
			}
			beforeTree = weeklyTree(t, root)
			out, stderr = runReadOnly("--check", proposalPath, "--json")
			assertRechecked(out, stderr, "already present", "")
			weeklyWrite(t, root, other, []byte("- Unrelated policy drift.\n"))
			out, stderr, err = run("--check", proposalPath, "--json")
			assertPrivate(out, stderr)
			assertReviewLessonJSONFailure(t, out, stderr, err, "policy changes")
		})
	}
}

func TestRepoReviewLessonInput(t *testing.T) {
	for _, flags := range [][]string{nil, {"--request", "{}"}, {"--request", "", "--check", ""}} {
		cmd := newRootCmdWithOptions(&RootOptions{})
		cmd.SetArgs(append([]string{"repo", "review-lesson"}, flags...))
		if err := cmd.Execute(); err == nil {
			t.Fatal("accepted invalid flags", flags)
		}
	}
	missing := filepath.Join(t.TempDir(), privateWeekly+".json")
	cmd := newRootCmdWithOptions(&RootOptions{})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"repo", "review-lesson", "--request", missing, "--json"})
	err := cmd.Execute()
	assertReviewLessonJSONFailure(t, stdout.String(), stderr.String(), err, "lesson review file")
	if strings.Contains(stdout.String(), privateWeekly) || strings.Contains(stdout.String(), filepath.Dir(missing)) {
		t.Fatal("JSON failure exposed the input path")
	}
	for _, raw := range []string{"{} {}", "{\"unknown\":1}", "null {}"} {
		root := t.TempDir()
		weeklyWrite(t, root, "request.json", []byte(raw))
		var request workflow.LessonReviewRequest
		if err := readLessonReviewJSON(filepath.Join(root, "request.json"), 1024, &request); err == nil {
			t.Fatalf("accepted bad JSON %s", raw)
		}
	}
}

func assertReviewLessonJSONFailure(t *testing.T, stdout, stderr string, runErr error, reason string) {
	t.Helper()
	var failure map[string]string
	err := json.Unmarshal([]byte(stdout), &failure)
	if runErr == nil || stderr != "" || err != nil || len(failure) != 3 ||
		failure["kind"] != "review-lesson" || failure["status"] != "failed" ||
		!strings.Contains(failure["error"], reason) {
		t.Fatalf("expected one review-lesson failure for %q: stdout=%q stderr=%q error=%v", reason, stdout, stderr, runErr)
	}
}
