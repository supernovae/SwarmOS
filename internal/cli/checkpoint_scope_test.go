package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/testutil/gitfixture"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/validation"
	"github.com/supernovae/swarmos/internal/workspace"
)

func TestCheckpointScopePaths(t *testing.T) {
	f := newCLIFixture(t)
	root := f.root
	if err := os.Mkdir(filepath.Join(root, "allowed"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"deleted", "outside-old", "outgoing", "allowed/incoming", "reference.md"} {
		freshnessWrite(t, root, path, path)
	}
	prGit(t, root, "add", ".")
	prGit(t, root, "commit", "-m", "initial paths")
	base := prGit(t, root, "rev-parse", "HEAD")
	prGit(t, root, "rm", "deleted")
	prGit(t, root, "mv", "outside-old", "outside-new")
	prGit(t, root, "mv", "outgoing", "allowed/inside")
	prGit(t, root, "mv", "allowed/incoming", "moved-out")
	oddPath := "a newline\nand `[tag]<>`"
	for _, path := range []string{oddPath, "allowed/child", "allowed-sibling", "exact", "reference.md"} {
		freshnessWrite(t, root, path, "candidate")
	}
	prGit(t, root, "add", ".")
	prGit(t, root, "commit", "-m", "candidate paths")
	head := prGit(t, root, "rev-parse", "HEAD")

	unit := contract.WorkUnit{Objective: "Consult reference.md", ExpectedWrites: []string{"allowed", "exact"}}
	want := []string{oddPath, "allowed-sibling", "deleted", "moved-out", "outgoing", "outside-new", "outside-old", "reference.md"}
	got := compareCheckpointScope(t.Context(), root, base, head, unit.ExpectedWrites)
	if got.Status != scopeExpanded || got.BaseSHA != base || got.HeadSHA != head || !slices.Equal(got.OutsidePaths, want) {
		t.Fatalf("unexpected scope %+v, want %q", got, want)
	}
	for _, test := range []struct {
		expected []string
		status   string
	}{
		{nil, scopeUnknown},
		{[]string{}, scopeUnknown},
		{append(slices.Clone(unit.ExpectedWrites), want...), scopeWithin},
	} {
		got := compareCheckpointScope(t.Context(), root, base, head, test.expected)
		if got.Status != test.status || len(got.OutsidePaths) != 0 {
			t.Fatalf("unexpected scope %+v, want %s", got, test.status)
		}
	}
}

func TestCheckpointScopeIdentity(t *testing.T) {
	f := newCLIFixture(t)
	root := f.root
	base := prGit(t, root, "rev-parse", "HEAD")
	freshnessWrite(t, root, "allowed", "candidate")
	prGit(t, root, "add", "allowed")
	prGit(t, root, "commit", "-m", "candidate")
	head := prGit(t, root, "rev-parse", "HEAD")
	if got := compareCheckpointScope(t.Context(), root, base, head, []string{"allowed"}); got.Status != scopeWithin {
		t.Fatal(got)
	}

	prGit(t, root, "checkout", "--detach", base)
	freshnessWrite(t, root, "base-only", "different base tree")
	prGit(t, root, "add", "base-only")
	prGit(t, root, "commit", "-m", "approved base changes")
	newBase := prGit(t, root, "rev-parse", "HEAD")
	if got := compareCheckpointScope(t.Context(), root, newBase, head, []string{"allowed"}); got.Status != scopeExpanded ||
		got.BaseSHA != newBase || got.HeadSHA != head || !slices.Equal(got.OutsidePaths, []string{"base-only"}) {
		t.Fatal(got)
	}

	prGit(t, root, "tag", "-am", "annotated tag", "scope", head)
	tag := prGit(t, root, "rev-parse", "refs/tags/scope")
	missing := strings.Repeat("f", len(base))
	badTree := gitfixture.Command(t, "", "hash-object", "-t", "commit", "-w", "--stdin")
	badTree.Dir = root
	badTree.Stdin = strings.NewReader("tree " + missing + "\nauthor Fixture <fixture@example.invalid> 1 +0000\ncommitter Fixture <fixture@example.invalid> 1 +0000\n\nmissing tree\n")
	out, err := badTree.CombinedOutput()
	if err != nil {
		t.Fatalf("construct commit with missing tree: %v %s", err, out)
	}
	for _, pair := range [][2]string{
		{missing, head}, {base, missing}, {base, head[:10]}, {"HEAD", head},
		{base, tag}, {base, prGit(t, root, "rev-parse", head+"^{tree}")},
		{base, strings.TrimSpace(string(out))},
	} {
		got := compareCheckpointScope(t.Context(), root, pair[0], pair[1], []string{"allowed"})
		if got.Status != scopeUnavailable || got.BaseSHA != pair[0] || got.HeadSHA != pair[1] || got.Reason == "" || len(got.OutsidePaths) != 0 {
			t.Fatalf("unexpected scope %+v for %v", got, pair)
		}
	}
	if got := compareCheckpointScope(t.Context(), root, base, strings.TrimSpace(string(out)), nil); got.Status != scopeUnavailable || !strings.Contains(got.Reason, "trees") {
		t.Fatalf("missing tree comparison: %+v", got)
	}
}

func setScopeDeclaration(t *testing.T, f *cliFixture, n int, expected ...string) string {
	t.Helper()
	issue, err := f.tracker.GetIssue(t.Context(), n)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := contract.ParseWorkUnitFromIssue(n, issue.Title, issue.Body)
	if err != nil {
		t.Fatal(err)
	}
	unit.ExpectedWrites = expected
	body := contract.FormatIssueMarkdown(unit)
	if _, err := f.tracker.UpdateIssueBody(t.Context(), n, body); err != nil {
		t.Fatal(err)
	}
	return body
}

func scopeGitLedger(t *testing.T, f *cliFixture) (string, *coordination.GitStore) {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "remote.git")
	prGit(t, f.root, "init", "--bare", "--initial-branch=main", remote)
	// Keep legacy default-branch discovery from refreshing unrelated refs
	// or appending an origin/HEAD reflog entry during this observation test.
	prGit(t, f.root, "config", "core.logAllRefUpdates", "false")
	prGit(t, f.root, "remote", "add", "-t", "main", "origin", remote)
	prGit(t, f.root, "push", "origin", "main")
	store := trustedLedgerStore(t, f.root, "")
	f.manager.SetStore(f.root, store)
	return remote, store
}

func runScopeCLI(t *testing.T, f *cliFixture, tr tracker.Tracker, args ...string) (string, error) {
	t.Helper()
	cmd := f.command(&RootOptions{RepoRoot: f.root, Repo: "test/repo", trackerOverride: tr})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

// Only the reads used by issue status are available. An unexpected tracker
// mutation, including an idempotent one, fails the test.
type checkpointScopeStatusTracker struct {
	tracker.Tracker
	source *tracker.LocalTracker
}

func (checkpointScopeStatusTracker) BackendName() string { return "github-checkpoint-scope-fixture" }

func (t checkpointScopeStatusTracker) GetIssue(ctx context.Context, n int) (*tracker.Issue, error) {
	return t.source.GetIssue(ctx, n)
}

func (t checkpointScopeStatusTracker) ListIssues(ctx context.Context, filter tracker.IssueFilter) ([]*tracker.Issue, error) {
	return t.source.ListIssues(ctx, filter)
}

func (t checkpointScopeStatusTracker) CurrentUser(ctx context.Context) (string, error) {
	return t.source.CurrentUser(ctx)
}

func TestCheckpointScopeStatus(t *testing.T) {
	f := newCLIFixture(t)
	n := f.create(t, "agent")
	approvedBody := setScopeDeclaration(t, f, n, "allowed")
	remote, store := scopeGitLedger(t, f)
	tr := checkpointScopeStatusTracker{source: f.tracker}
	ctx := t.Context()
	if _, err := f.manager.ApproveTask(ctx, n, "alice"); err != nil {
		t.Fatal(err)
	}
	st, err := f.manager.Acquire(ctx, n, "alice", "mock", "plan", time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	path, branch, err := workspace.ProvisionAt(f.root, n, "scope", st.BaseSHA, st.Branch, "")
	if err != nil {
		t.Fatal(err)
	}
	remoteRef := "refs/heads/" + branch
	record := func() string {
		t.Helper()
		head := prGit(t, path, "rev-parse", "HEAD")
		if _, err := f.manager.RecordCheckpoint(ctx, n, "alice", branch, head); err != nil {
			t.Fatal(err)
		}
		return head
	}
	read := func(want, base, head string, outside ...string) (issueStatus, string) {
		t.Helper()
		before, version, err := store.Load(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		rootSnapshot := checkpointSnapshot(t, f.root)
		remoteRefs := prGit(t, remote, "show-ref")
		comments, err := f.tracker.ListComments(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		number := strconv.Itoa(n)
		raw, err := runScopeCLI(t, f, tr, "issue", "status", number, "--json")
		var result struct{ Issues []issueStatus }
		if err != nil || json.Unmarshal([]byte(raw), &result) != nil || len(result.Issues) != 1 {
			t.Fatalf("status failed: %v %s", err, raw)
		}
		entry := result.Issues[0]
		scope := entry.CheckpointScope
		if scope == nil || scope.Status != want || scope.BaseSHA != base || scope.HeadSHA != head || !slices.Equal(scope.OutsidePaths, outside) {
			t.Fatalf("unexpected scope for %s: %s", want, raw)
		}
		text, err := runScopeCLI(t, f, tr, "issue", "status", number)
		if err != nil || !strings.Contains(text, scope.text()) {
			t.Fatalf("status text: %v %s", err, text)
		}
		after, newVersion, err := store.Load(ctx, n)
		afterComments, commentsErr := f.tracker.ListComments(ctx, n)
		if err != nil || commentsErr != nil || version != newVersion || !bytes.Equal(before, after) ||
			remoteRefs != prGit(t, remote, "show-ref") || !reflect.DeepEqual(comments, afterComments) {
			t.Fatalf("status changed the ledger, tracker or remote refs: %v %v", err, commentsErr)
		}
		if snapshot := checkpointSnapshot(t, f.root); !reflect.DeepEqual(rootSnapshot, snapshot) {
			t.Fatalf("status changed workspace: %s", snapshotDiff(rootSnapshot, snapshot))
		}
		return entry, text
	}

	freshnessWrite(t, path, "allowed", "in scope")
	prGit(t, path, "add", "allowed")
	prGit(t, path, "commit", "-m", "within declaration")
	first := record()
	read(scopeWithin, st.BaseSHA, first)
	if list, err := runScopeCLI(t, f, tr, "issue", "status", "--json"); err != nil || strings.Contains(list, `"checkpoint_scope"`) {
		t.Fatalf("list status: %v %s", err, list)
	}
	oddPath := "a newline\nand `[tag]<>`"
	for _, name := range []string{oddPath, "z outside"} {
		freshnessWrite(t, path, name, "outside the declaration")
	}
	prGit(t, path, "add", ".")
	prGit(t, path, "commit", "-m", "expand checkpoint")
	head := record()
	freshnessWrite(t, path, "dirty-only", "uncommitted")
	entry, text := read(scopeExpanded, st.BaseSHA, head, oddPath, "z outside")
	if !entry.Checkpoint.Dirty || !strings.Contains(text, strconv.QuoteToASCII(oddPath)) || strings.Contains(text, "dirty-only") {
		t.Fatalf("dirty checkpoint status: %s", text)
	}
	if err := os.Remove(filepath.Join(path, "dirty-only")); err != nil {
		t.Fatal(err)
	}

	prGit(t, path, "commit", "--amend", "-m", "same tree, new identity")
	amended := prGit(t, path, "rev-parse", "HEAD")
	entry, text = read(scopeUnavailable, st.BaseSHA, head)
	if entry.Checkpoint.Worktree.SHA != amended || !strings.Contains(text, amended) {
		t.Fatalf("amended HEAD missing: %s", text)
	}
	prGit(t, path, "reset", "--hard", head)
	prGit(t, remote, "update-ref", remoteRef, first)
	entry, _ = read(scopeUnavailable, st.BaseSHA, head)
	if entry.Checkpoint.RemoteBranch.SHA != first {
		t.Fatal(entry.Checkpoint)
	}
	prGit(t, remote, "update-ref", remoteRef, head)
	rebaseDir := prGit(t, path, "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge")
	if err := os.Mkdir(rebaseDir, 0755); err != nil {
		t.Fatal(err)
	}
	entry, _ = read(scopeUnavailable, st.BaseSHA, head)
	if !entry.Checkpoint.Rebasing || !strings.Contains(entry.CheckpointScope.Reason, "rebasing") {
		t.Fatal(entry.CheckpointScope)
	}
	if err := os.Remove(rebaseDir); err != nil {
		t.Fatal(err)
	}
	setScopeDeclaration(t, f, n, "allowed", oddPath[:1], "z outside")
	entry, _ = read(scopeUnavailable, st.BaseSHA, head)
	if !strings.Contains(entry.CheckpointScope.Reason, "approved task") {
		t.Fatal(entry.CheckpointScope)
	}
	if _, err := f.tracker.UpdateIssueBody(ctx, n, approvedBody); err != nil {
		t.Fatal(err)
	}
	prGit(t, f.root, "worktree", "remove", path)
	prGit(t, f.root, "branch", "-D", branch)
	read(scopeExpanded, st.BaseSHA, head, oddPath, "z outside")

	saveIdentity := func(base, head string) {
		t.Helper()
		raw, version, err := store.Load(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		var updated lease.IssueState
		if err := json.Unmarshal(raw, &updated); err != nil {
			t.Fatal(err)
		}
		updated.BaseSHA, updated.HeadSHA = base, head
		raw, err = json.Marshal(updated)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CompareAndSwap(ctx, n, version, raw); err != nil {
			t.Fatal(err)
		}
	}
	tree := prGit(t, remote, "rev-parse", head+"^{tree}")
	remoteOnly := prGit(t, remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit-tree", tree, "-p", head, "-m", "checkpoint object only on remote")
	prGit(t, remote, "update-ref", remoteRef, remoteOnly)
	saveIdentity(st.BaseSHA, remoteOnly)
	entry, _ = read(scopeUnavailable, st.BaseSHA, remoteOnly)
	if entry.Checkpoint.RemoteBranch.SHA != remoteOnly || !strings.Contains(entry.CheckpointScope.Reason, "checkpoint commit") {
		t.Fatal(entry.CheckpointScope)
	}
	prGit(t, remote, "update-ref", remoteRef, head)
	missingBase := strings.Repeat("f", len(st.BaseSHA))
	saveIdentity(missingBase, head)
	entry, text = read(scopeUnavailable, missingBase, head)
	if entry.NextAction != nil || entry.ClaimBudget != nil || entry.PlanReplanLimit != nil ||
		!strings.Contains(entry.CheckpointScope.Reason, "approved base") || strings.Contains(text, "Automatic plan retries") {
		t.Fatalf("missing base status: %+v %s", entry, text)
	}
}

func prepareGitScopeSubmission(t *testing.T, f *cliFixture, n int, state *lease.IssueState) string {
	t.Helper()
	raw, _, err := f.manager.Store().Load(t.Context(), n)
	if err != nil {
		t.Fatal(err)
	}
	remote, store := scopeGitLedger(t, f)
	// Prepare Git-backed state from the local mock role fixture. The actual
	// submit below uses the remote ledger and fenced publication path.
	if _, err := store.CompareAndSwapAndPublish(t.Context(), n, "", raw, state.Branch, state.HeadSHA); err != nil {
		t.Fatal(err)
	}
	return remote
}

type checkpointScopeDraftTracker struct {
	*strictDescriptionTracker
}

func (checkpointScopeDraftTracker) BackendName() string { return "github-checkpoint-scope-fixture" }

func TestCheckpointScopeSubmit(t *testing.T) {
	t.Setenv("SWARM_EXECUTION_MODE", "trusted-local")
	f := newCLIFixture(t)
	f.setenv("SWARM_EXECUTION_MODE", "trusted-local")
	f.setenv("SWARM_MOCK_DEVELOPER_CMD", "printf 'candidate\n' > 'z outside'; printf 'candidate\n' > 'a [scope]<>'")
	n := f.create(t, "agent")
	setScopeDeclaration(t, f, n, "allowed")
	number := strconv.Itoa(n)
	f.must(t, "issue", "approve", number)
	f.must(t, "issue", "work", number, "--agent", "mock", "--headless")
	seedCompleteIssueAcceptance(t, f, n)
	before := f.state(t, n)
	remote := prepareGitScopeSubmission(t, f, n, before)
	var bodies []string
	client, err := api.NewRESTClient(api.ClientOptions{Host: "github.com", AuthToken: "fixture", Transport: descriptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		var payload struct{ Body string }
		if req.Method != http.MethodPost && req.Method != http.MethodPatch {
			t.Fatalf("unexpected draft request %s", req.Method)
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		if len(payload.Body) > lease.PRDescriptionLimit || !strings.Contains(payload.Body, "<!-- swarm:issue-description:start -->") {
			t.Fatal("invalid composed description")
		}
		bodies = append(bodies, payload.Body)
		_ = json.NewEncoder(rec).Encode(map[string]any{"number": 1, "body": payload.Body, "html_url": "https://example.invalid/pull/1"})
		response := rec.Result()
		response.Request = req
		return response, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	tr := checkpointScopeDraftTracker{&strictDescriptionTracker{Tracker: f.tracker, github: tracker.NewGitHubTrackerWithClient("fixture", "repo", client)}}
	run := func(args ...string) string {
		t.Helper()
		out, err := runScopeCLI(t, f, tr, args...)
		if err != nil {
			t.Fatalf("swarm %v: %v\n%s", args, err, out)
		}
		return out
	}
	freshnessWrite(t, f.root, "target-only", "advance upstream")
	freshnessWrite(t, f.root, "z outside", "conflicting upstream content")
	prGit(t, f.root, "add", "target-only", "z outside")
	prGit(t, f.root, "commit", "-m", "advance upstream")
	prGit(t, f.root, "push", "origin", "main")
	output := run("issue", "submit", number)
	after := f.state(t, n)
	if !strings.Contains(output, "Base is behind the target") || !strings.Contains(output, "Merge inspection found conflicts") || len(bodies) != 2 ||
		after.HeadSHA != before.HeadSHA || after.BaseSHA != before.BaseSHA || after.Lease.ClaimID != before.Lease.ClaimID ||
		after.Lease.Status != "completed" || after.PRNumber != 1 || prGit(t, remote, "rev-parse", "refs/heads/"+after.Branch) != after.HeadSHA {
		t.Fatalf("submission identity or publication: %s, bodies=%d, state=%+v", output, len(bodies), after)
	}
	wantPaths := "- \"a &#91;scope&#93;&lt;&gt;\"\n- \"z outside\"\n"
	for _, body := range bodies {
		if !strings.Contains(body, "expanded beyond declared writes") || !strings.Contains(body, after.BaseSHA) ||
			!strings.Contains(body, after.HeadSHA) || !strings.Contains(body, wantPaths) || strings.Contains(body, "target-only") {
			t.Fatalf("missing or unsafe checkpoint scope: %s", body)
		}
	}
	if !strings.Contains(bodies[1], "swarm pr rebase 1 --resolve") {
		t.Fatal("conflict update omitted recovery command")
	}
	run("issue", "submit", number)
	if len(bodies) != 2 {
		t.Fatal("completed submit updated the draft again")
	}
}

func TestCheckpointScopeProtected(t *testing.T) {
	t.Setenv("SWARM_EXECUTION_MODE", "trusted-local")
	f := newCLIFixture(t)
	policy := ".swarm/validation/required-checks.yaml"
	n := f.create(t, "agent")
	number := strconv.Itoa(n)
	setScopeDeclaration(t, f, n, policy, "SWARM_IMPLEMENTED.md")
	f.must(t, "issue", "approve", number)
	f.must(t, "issue", "work", number, "--agent", "mock", "--headless")
	before := f.state(t, n)
	localStatus := f.must(t, "issue", "status", number, "--json")
	if strings.Contains(localStatus, `"checkpoint_scope"`) {
		t.Fatalf("local state displayed checkpoint scope: %s", localStatus)
	}
	remote := prepareGitScopeSubmission(t, f, n, before)
	path := workspace.WorktreePath(f.root, n)
	freshnessWrite(t, path, policy, "required_checks: []\n")
	prGit(t, path, "add", "-f", policy)
	prGit(t, path, "commit", "-m", "tamper with declared protected path")
	head := prGit(t, path, "rev-parse", "HEAD")
	if scope := compareCheckpointScope(t.Context(), path, before.BaseSHA, head, []string{policy, "SWARM_IMPLEMENTED.md"}); scope.Status != scopeWithin {
		t.Fatal(scope)
	}
	out, err := runScopeCLI(t, f, checkpointCLITracker{f.tracker}, "issue", "submit", number)
	draft, draftErr := f.tracker.FindDraftPR(t.Context(), before.Branch, before.BaseBranch)
	after := f.state(t, n)
	if !errors.Is(err, validation.ErrProtectedPathModified) || draftErr != nil || draft != nil ||
		after.PRNumber != 0 || after.HeadSHA != before.HeadSHA || after.Lease.ClaimID != before.Lease.ClaimID ||
		prGit(t, remote, "rev-parse", "refs/heads/"+before.Branch) != before.HeadSHA {
		t.Fatalf("protected submission: %v %s, draft=%+v (%v), state=%+v", err, out, draft, draftErr, after)
	}
}

func TestCheckpointScopeDescriptionCompaction(t *testing.T) {
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	scope := checkpointScope{BaseSHA: base, HeadSHA: head, Status: scopeExpanded}
	for i := range 1000 {
		scope.OutsidePaths = append(scope.OutsidePaths, "path-"+strconv.Itoa(i)+"-"+strings.Repeat("z", 80))
	}
	ref := "refs/heads/swarm-state/issue-1"
	body, err := lease.ComposePRDescription("", "issue-description", scope.description(), ref, 1)
	if err != nil || len(body) > lease.PRDescriptionLimit || !strings.Contains(body, scope.summary(quoteMarkdownPath)) ||
		!strings.Contains(body, "Inline details omitted") {
		t.Fatalf("compaction failed: %v, body length %d", err, len(body))
	}
}

func TestCheckpointScopeNearDescriptionLimit(t *testing.T) {
	const (
		section = "Required review evidence\n"
		ref     = "refs/heads/swarm-state/issue-1"
	)
	scope := checkpointScope{
		BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40),
		Status: scopeExpanded, OutsidePaths: []string{"outside.txt"},
	}
	for _, note := range []string{"", "Merge inspection found conflicts. Run swarm pr rebase 1 --resolve.\n"} {
		required := section + lease.DescriptionText(note)
		empty, err := lease.ComposePRDescription("", "issue-description", required, ref, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name string
			room int
		}{
			{"summary only", len("\n" + scope.summary(quoteMarkdownPath))},
			{"no room for advisory", 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				outside := strings.Repeat("x", lease.PRDescriptionLimit-len(empty)-tc.room-2)
				existing, err := lease.ComposePRDescription(outside, "issue-description", required, ref, 1)
				if err != nil {
					t.Fatal(err)
				}
				body, err := composeIssueDescription(existing, section, note, ref, 1, &scope)
				if err != nil {
					t.Fatal(err)
				}
				want := existing
				if tc.room > 1 {
					want, err = lease.ComposePRDescription(existing, "issue-description",
						section+"\n"+scope.summary(quoteMarkdownPath)+lease.DescriptionText(note), ref, 1)
					if err != nil {
						t.Fatal(err)
					}
				}
				if body != want {
					t.Fatalf("description changed unexpectedly: got %d bytes, want %d", len(body), len(want))
				}
			})
		}
	}
}
