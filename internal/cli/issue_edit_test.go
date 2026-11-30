package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/supernovae/swarmos/internal/testutil/gitfixture"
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
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workflow"
	"github.com/supernovae/swarmos/internal/workspace"
)

type editRecordingTracker struct {
	tracker.Tracker
	reads, writes int
	onRead        func(int, *tracker.Issue) error
	fail          string
}

func (r *editRecordingTracker) GetIssue(ctx context.Context, n int) (*tracker.Issue, error) {
	r.reads++
	i, err := r.Tracker.GetIssue(ctx, n)
	if err == nil && r.onRead != nil {
		err = r.onRead(r.reads, i)
	}
	return i, err
}
func (r *editRecordingTracker) UpdateIssueBody(ctx context.Context, n int, b string) (*tracker.Issue, error) {
	r.writes++
	if r.fail == "body" {
		return nil, errors.New("body failure")
	}
	return r.Tracker.UpdateIssueBody(ctx, n, b)
}
func (r *editRecordingTracker) UpdateIssueTitle(ctx context.Context, n int, b string) (*tracker.Issue, error) {
	r.writes++
	if r.fail == "title" {
		return nil, errors.New("title failure")
	}
	return r.Tracker.UpdateIssueTitle(ctx, n, b)
}
func (r *editRecordingTracker) RemoveLabel(ctx context.Context, n int, l string) error {
	r.writes++
	if r.fail == "remove" {
		return errors.New("remove failure")
	}
	return r.Tracker.RemoveLabel(ctx, n, l)
}
func (r *editRecordingTracker) AddLabels(ctx context.Context, n int, l []string) error {
	r.writes++
	if r.fail == "labels" {
		return errors.New("labels failure")
	}
	return r.Tracker.AddLabels(ctx, n, l)
}
func (r *editRecordingTracker) CreateComment(ctx context.Context, n int, b string) (*tracker.Comment, error) {
	r.writes++
	return r.Tracker.CreateComment(ctx, n, b)
}

func newEditFixture(t *testing.T) (*cliFixture, *tracker.Issue, *editRecordingTracker) {
	t.Helper()
	f := newCLIFixture(t)
	body := contract.FormatIssueMarkdown(&contract.WorkUnit{Objective: "old objective", Constraints: []string{"keep"}, Acceptance: []string{"works"}, Workflow: "feature"})
	i, err := f.tracker.CreateIssue(context.Background(), "title", body, []string{"custom"})
	if err != nil {
		t.Fatal(err)
	}
	return f, i, &editRecordingTracker{Tracker: f.tracker}
}
func runEdit(f *cliFixture, r tracker.Tracker, now time.Time, args ...string) (string, error) {
	opts := f.options(&RootOptions{RepoRoot: f.root, trackerOverride: r, nowFn: func() time.Time { return now }})
	cmd := newIssueEditCmd(opts)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}
func TestIssueEditFlags(t *testing.T) {
	t.Parallel()
	cmd := newIssueEditCmd(&RootOptions{})
	for _, name := range []string{"title", "objective", "constraint", "acceptance", "depends-on", "gate", "workflow", "dry-run", "json"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Fatal(name)
		}
	}
	if cmd.Flags().Lookup("ready") != nil {
		t.Fatal("edit may not approve")
	}
	for _, args := range [][]string{nil, {"1", "2"}, {"bad"}} {
		cmd := newIssueEditCmd(&RootOptions{})
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Fatal(args)
		}
	}
}
func TestIssueEditReplacement(t *testing.T) {
	t.Parallel()
	f, i, r := newEditFixture(t)
	out, err := runEdit(f, r, time.Now(), fmt.Sprint(i.Number), "--constraint", "one", "--constraint", "two", "--depends-on=")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got, _ := f.tracker.GetIssue(context.Background(), i.Number)
	wu, err := contract.ParseWorkUnitFromIssue(i.Number, got.Title, got.Body)
	if err != nil || !reflect.DeepEqual(wu.Constraints, []string{"one", "two"}) || wu.Workflow != "feature" || len(wu.DependsOn) != 0 {
		t.Fatalf("%+v %v", wu, err)
	}
}
func TestIssueEditDryRunAndLint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		args    []string
		invalid bool
	}{
		{"changed", []string{"--objective", "new objective", "--dry-run"}, false},
		{"json", []string{"--title", "new title", "--dry-run", "--json"}, false},
		{"invalid", []string{"--objective", "", "--dry-run"}, true},
		{"invalid json", []string{"--gate", "bad", "--dry-run", "--json"}, true},
		{"invalid normal", []string{"--acceptance", ""}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, i, r := newEditFixture(t)
			out, err := runEdit(f, r, time.Now(), append([]string{fmt.Sprint(i.Number)}, tc.args...)...)
			if (err != nil) != tc.invalid {
				t.Fatalf("%v %s", err, out)
			}
			if r.writes != 0 {
				t.Fatalf("%d writes", r.writes)
			}
			got, _ := f.tracker.GetIssue(context.Background(), i.Number)
			if !reflect.DeepEqual(i, got) {
				t.Fatal("tracker changed")
			}
			if strings.Contains(tc.name, "json") {
				var v issueEditPreview
				if e := json.Unmarshal([]byte(out), &v); e != nil {
					t.Fatalf("%v: %s", e, out)
				}
			} else if !strings.Contains(out, "Lint:") {
				t.Fatal(out)
			}
		})
	}
}
func TestIssueEditApproval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		args    []string
		changed bool
	}{
		{"changed", []string{"--objective", "new objective"}, true},
		{"title", []string{"--title", "new title"}, true},
		{"no-op", nil, false},
		{"same digest", []string{"--objective", "old objective"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, i, r := newEditFixture(t)
			ctx := context.Background()
			_, err := f.manager.ApproveTask(ctx, i.Number, "alice")
			if err != nil {
				t.Fatal(err)
			}
			approved, _ := f.manager.GetCurrentState(ctx, i.Number)
			out, err := runEdit(f, r, time.Now(), append([]string{fmt.Sprint(i.Number)}, tc.args...)...)
			if err != nil {
				t.Fatalf("%v %s", err, out)
			}
			state, _ := f.manager.GetCurrentState(ctx, i.Number)
			if !reflect.DeepEqual(approved, state) {
				t.Fatal("approval state mutated")
			}
			got, _ := f.tracker.GetIssue(ctx, i.Number)
			has := func(label string) bool {
				for _, l := range got.Labels {
					if l == label {
						return true
					}
				}
				return false
			}
			if !has("custom") || has("swarm:ready") == tc.changed || has("swarm:draft") != tc.changed {
				t.Fatal(got.Labels)
			}
			if tc.changed && !strings.Contains(out, fmt.Sprintf("swarm issue approve %d", i.Number)) {
				t.Fatal(out)
			}
		})
	}
}
func TestIssueEditClaim(t *testing.T) {
	t.Parallel()
	for _, owner := range []string{"alice", "bob"} {
		t.Run(owner, func(t *testing.T) {
			f, i, r := newEditFixture(t)
			ctx := context.Background()
			if _, err := f.manager.ApproveTask(ctx, i.Number, "alice"); err != nil {
				t.Fatal(err)
			}
			if owner != "alice" {
				cfg, _ := harness.LoadConfig(f.root)
				f.manager = lease.NewManager(f.tracker.WithUser(owner, "OWNER"), cfg.Security)
				if err := f.manager.ConfigureStore(f.root); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			f.manager.SetNowFunc(func() time.Time { return now })
			st, err := f.manager.Acquire(ctx, i.Number, owner, "mock", "plan", time.Hour, 3)
			if err != nil {
				t.Fatal(err)
			}
			for _, dry := range []bool{false, true} {
				args := []string{fmt.Sprint(i.Number), "--objective", "new objective"}
				if dry {
					args = append(args, "--dry-run")
				}
				out, err := runEdit(f, r, now, args...)
				if err == nil || !strings.Contains(out+err.Error(), owner) || !strings.Contains(out+err.Error(), st.Lease.ExpiresAt.Format(time.RFC3339)) || !strings.Contains(out+err.Error(), fmt.Sprintf("claim owner can run swarm issue release %d", i.Number)) || !strings.Contains(out+err.Error(), fmt.Sprintf("maintainer can run swarm issue revoke %d --reason 'explain recovery'", i.Number)) {
					t.Fatalf("%v %s", err, out)
				}
			}
			if r.writes != 0 {
				t.Fatal("wrote under active claim")
			}
			if out, err := runEdit(f, r, st.Lease.ExpiresAt, fmt.Sprint(i.Number), "--objective", "new objective"); err != nil {
				t.Fatalf("expired: %v %s", err, out)
			}
		})
	}
}
func TestIssueEditConcurrent(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"parent", "body", "title", "epic", "error", "claim"} {
		t.Run(kind, func(t *testing.T) {
			f, i, r := newEditFixture(t)
			ctx := context.Background()
			r.onRead = func(read int, got *tracker.Issue) error {
				if read == 2 {
					switch kind {
					case "body":
						got.Body += "web edit"
					case "title":
						got.Title = "web title"
					case "parent":
						got.Labels = append(got.Labels, tracker.ParentLabel)
					case "epic":
						got.Type = "Epic"
					case "error":
						return errors.New("read failed")

					}
				}
				return nil
			}
			if kind == "claim" {
				r.onRead = func(read int, got *tracker.Issue) error {
					if read == 1 {
						if _, err := f.manager.ApproveTask(ctx, i.Number, "alice"); err != nil {
							return err
						}
						_, err := f.manager.Acquire(ctx, i.Number, "alice", "mock", "plan", time.Hour, 3)
						return err
					}
					return nil
				}
			}
			_, err := runEdit(f, r, time.Now(), fmt.Sprint(i.Number), "--objective", "new objective")
			if err == nil || r.writes != 0 {
				t.Fatalf("err=%v writes=%d", err, r.writes)
			}
		})
	}
}
func TestIssueEditEpicAuthorizationFork(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"parent", "epic", "unauthorized", "fork"} {
		t.Run(kind, func(t *testing.T) {
			f, i, r := newEditFixture(t)
			if kind == "parent" {
				r.onRead = func(_ int, i *tracker.Issue) error { i.Labels = append(i.Labels, tracker.ParentLabel); return nil }
			}
			if kind == "epic" {
				r.onRead = func(_ int, i *tracker.Issue) error { i.Type = "Epic"; return nil }
			}
			if kind == "unauthorized" {
				r.Tracker = f.tracker.WithUser("outsider", "NONE")
			}
			opts := f.options(&RootOptions{RepoRoot: f.root, trackerOverride: r, Fork: kind == "fork"})
			cmd := newIssueEditCmd(opts)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{fmt.Sprint(i.Number), "--objective", "new objective"})
			if err := cmd.Execute(); err == nil || r.writes != 0 {
				t.Fatalf("%v writes=%d", err, r.writes)
			}
		})
	}
}
func TestIssueEditApprovalPartialFailure(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"body", "title", "remove", "labels"} {
		t.Run(step, func(t *testing.T) {
			f, i, r := newEditFixture(t)
			ctx := context.Background()
			_, err := f.manager.ApproveTask(ctx, i.Number, "alice")
			if err != nil {
				t.Fatal(err)
			}
			approved, _ := f.manager.GetCurrentState(ctx, i.Number)
			r.fail = step
			_, err = runEdit(f, r, time.Now(), fmt.Sprint(i.Number), "--objective", "new objective", "--title", "new title")
			if err == nil || !strings.Contains(err.Error(), "failed to") || !strings.Contains(err.Error(), "inspect issue") {
				t.Fatal(err)
			}
			state, _ := f.manager.GetCurrentState(ctx, i.Number)
			if !reflect.DeepEqual(approved, state) {
				t.Fatal("approval changed")
			}
			got, _ := f.tracker.GetIssue(ctx, i.Number)
			if step != "body" && !strings.Contains(got.Body, "new") {
				t.Fatal("unsafe rollback")
			}
		})
	}
}
func TestIssueEditDiff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ a, b string }{{"", "new\n"}, {"old\n", ""}, {"old", "new"}, {"same", "same\n"}, {strings.Repeat("old\n", 3000), strings.Repeat("new\n", 3000)}} {
		diff := issueEditDiff(tc.a, tc.b)
		if !strings.Contains(diff, "--- a/body\n+++ b/body\n@@ -") {
			t.Fatal(diff)
		}
		if (!strings.HasSuffix(tc.a, "\n") && tc.a != "" || !strings.HasSuffix(tc.b, "\n") && tc.b != "") && !strings.Contains(diff, "\\ No newline at end of file") {
			t.Fatal(diff)
		}
	}
	if issueEditDiff("same", "same") != "" {
		t.Fatal("unchanged diff")
	}
}

// A lease expires exactly at its recorded expiry, not one tick later.
func TestIssueEditClaimBoundary(t *testing.T) {
	t.Parallel()
	now := time.Now()
	st := &lease.IssueState{Lease: contract.Lease{Status: "active", ExpiresAt: now}}
	if err := issueEditClaim(st, 1, now); err != nil {
		t.Fatal(err)
	}
}

func TestIssueEditBackendGitHub(t *testing.T) {
	t.Parallel()
	f, i, _ := newEditFixture(t)
	ctx := context.Background()
	if _, err := f.manager.ApproveTask(ctx, i.Number, "alice"); err != nil {
		t.Fatal(err)
	}
	state, err := f.manager.GetCurrentState(ctx, i.Number)
	if err != nil {
		t.Fatal(err)
	}
	// Keep all Git coordination traffic inside a temporary bare origin.
	origin := filepath.Join(t.TempDir(), "origin.git")
	for _, args := range [][]string{{"init", "--bare", "--initial-branch=main", origin}, {"-C", f.root, "remote", "add", "origin", origin}, {"-C", f.root, "push", "origin", "HEAD:refs/heads/main"}} {
		if out, err := gitfixture.Command(t, "", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	store := trustedLedgerStore(t, f.root, "")
	// A recorded task branch is reported as unchanged by the title edit.
	state.Branch = workspace.BranchName(i.Number, "title")
	data, _ := json.Marshal(state)
	if _, err := store.CompareAndSwap(ctx, i.Number, "", data); err != nil {
		t.Fatal(err)
	}
	current, _ := f.tracker.GetIssue(ctx, i.Number)
	reads, patches, labelWrites := 0, 0, 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]string{"login": "alice", "type": "User"})
		case strings.HasSuffix(r.URL.Path, "/permission"):
			_ = json.NewEncoder(w).Encode(map[string]string{"permission": "write"})
		case strings.Contains(r.URL.Path, "/labels"):
			labelWrites++
			if r.Method == "DELETE" {
				w.WriteHeader(204)
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
		case strings.HasPrefix(r.URL.Path, "/repos/octo/swarm/issues/"):
			if r.Method == "GET" {
				reads++
			} else if r.Method == "PATCH" {
				patches++
				var p map[string]string
				if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
					t.Error(err)
				}
				if b, ok := p["body"]; ok {
					current.Body = b
				}
				if title, ok := p["title"]; ok {
					current.Title = title
				}
			} else {
				t.Errorf("unexpected %s", r.Method)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"number": i.Number, "title": current.Title, "body": current.Body, "user": map[string]string{"login": "alice"}, "labels": []map[string]string{{"name": "swarm:ready"}}})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client, err := api.NewRESTClient(api.ClientOptions{Host: "github.com", AuthToken: "test-token", Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		resp := rec.Result()
		resp.Request = req
		return resp, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	tr := tracker.NewGitHubTrackerWithClient("octo", "swarm", client)
	out, err := runEdit(f, tr, time.Now(), fmt.Sprint(i.Number), "--objective", "new objective", "--title", "new title", "--write-path", "internal/catalog/future.go")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(out, "Task branch: "+state.Branch+" (task branch stays as recorded") {
		t.Fatalf("missing branch notice: %s", out)
	}
	if reads != 2 || patches != 2 || labelWrites != 2 || current.Title != "new title" || !strings.Contains(current.Body, "new objective") {
		t.Fatalf("reads=%d patches=%d labels=%d issue=%+v", reads, patches, labelWrites, current)
	}
	parsed, err := contract.ParseWorkUnitFromIssue(i.Number, current.Title, current.Body)
	if err != nil || len(parsed.ExpectedWrites) != 1 || parsed.ExpectedWrites[0] != "internal/catalog/future.go" {
		t.Fatalf("GitHub edit declaration: %+v, %v", parsed, err)
	}

	after, _, err := store.Load(ctx, i.Number)
	if err != nil || string(after) != string(data) {
		t.Fatalf("state mutated: %v", err)
	}
}

func TestIssueEditState(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"corrupt", "unreadable", "missing"} {
		t.Run(kind, func(t *testing.T) {
			f, i, r := newEditFixture(t)
			dir := filepath.Join(f.root, ".swarm", "coordination")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, fmt.Sprintf("issue-%d.json", i.Number))
			switch kind {
			case "corrupt":
				if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if err := os.Symlink("missing", path); err != nil {
					t.Fatal(err)
				}
			}
			_, err := runEdit(f, r, time.Now(), fmt.Sprint(i.Number), "--objective", "new objective")
			if kind == "missing" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || r.writes != 0 {
				t.Fatalf("err=%v writes=%d", err, r.writes)
			}
		})
	}
}

func TestIssueEditApprovalStaleAndTrustedLabel(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"stale", "trusted label", "ready without state"} {
		t.Run(kind, func(t *testing.T) {
			f, i, r := newEditFixture(t)
			ctx := context.Background()
			if kind == "ready without state" {
				if err := f.tracker.AddLabels(ctx, i.Number, []string{"swarm:ready"}); err != nil {
					t.Fatal(err)
				}
			} else {
				if kind == "trusted label" {
					path := filepath.Join(f.root, ".swarm", "config.yaml")
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					data = bytes.ReplaceAll(data, []byte("swarm:ready"), []byte("custom:ready"))
					if err := os.WriteFile(path, data, 0600); err != nil {
						t.Fatal(err)
					}
					for _, args := range [][]string{{"add", ".swarm/config.yaml"}, {"commit", "-m", "custom ready label"}} {
						if out, err := gitfixture.Command(t, "", append([]string{"-C", f.root}, args...)...).CombinedOutput(); err != nil {
							t.Fatalf("%v %s", err, out)
						}
					}
				}
				if _, err := f.manager.ApproveTask(ctx, i.Number, "alice"); err != nil {
					t.Fatal(err)
				}
				if kind == "trusted label" {
					path := filepath.Join(f.root, ".swarm", "config.yaml")
					data, _ := os.ReadFile(path)
					if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte("custom:ready"), []byte("untrusted:ready")), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "stale" {
					if _, err := f.tracker.UpdateIssueBody(ctx, i.Number, strings.Replace(i.Body, "old objective", "stale objective", 1)); err != nil {
						t.Fatal(err)
					}
				}
			}
			out, err := runEdit(f, r, time.Now(), fmt.Sprint(i.Number), "--objective", "new objective")
			if err != nil {
				t.Fatalf("%v %s", err, out)
			}
			got, _ := f.tracker.GetIssue(ctx, i.Number)
			if kind == "ready without state" {
				if !strings.Contains(out, "no recorded approval") {
					t.Fatal(out)
				}
			} else {
				for _, label := range got.Labels {
					if strings.HasSuffix(label, ":ready") {
						t.Fatal(got.Labels)
					}
				}
			}
		})
	}
}

func TestIssueEditConcurrentStateRecheck(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"claim", "corrupt state"} {
		t.Run(kind, func(t *testing.T) {
			f, i, r := newEditFixture(t)
			ctx := context.Background()
			if _, err := f.manager.ApproveTask(ctx, i.Number, "alice"); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			f.manager.SetNowFunc(func() time.Time { return now })
			calls := 0
			opts := f.options(&RootOptions{RepoRoot: f.root, trackerOverride: r, nowFn: func() time.Time {
				calls++
				if calls == 1 { // Initial state has been inspected; the final read must catch this.
					if kind == "claim" {
						if _, err := f.manager.Acquire(ctx, i.Number, "alice", "mock", "plan", time.Hour, 3); err != nil {
							t.Fatal(err)
						}
					} else {
						path := filepath.Join(f.root, ".swarm", "coordination", fmt.Sprintf("issue-%d.json", i.Number))
						if err := os.WriteFile(path, []byte("invalid"), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				return now
			}})
			cmd := newIssueEditCmd(opts)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{fmt.Sprint(i.Number), "--objective", "new objective"})
			if err := cmd.Execute(); err == nil || r.writes != 0 {
				t.Fatalf("err=%v writes=%d", err, r.writes)
			}
		})
	}
}

func TestIssueEditDryRunApprovedAndClaimJSON(t *testing.T) {
	t.Parallel()
	for _, claim := range []bool{false, true} {
		t.Run(fmt.Sprint(claim), func(t *testing.T) {
			f, i, r := newEditFixture(t)
			ctx := context.Background()
			if _, err := f.manager.ApproveTask(ctx, i.Number, "alice"); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			f.manager.SetNowFunc(func() time.Time { return now })
			if claim {
				if _, err := f.manager.Acquire(ctx, i.Number, "alice", "mock", "plan", time.Hour, 3); err != nil {
					t.Fatal(err)
				}
			}
			before, _, err := f.manager.Store().Load(ctx, i.Number)
			if err != nil {
				t.Fatal(err)
			}
			oldIssue, _ := f.tracker.GetIssue(ctx, i.Number)
			out, err := runEdit(f, r, now, fmt.Sprint(i.Number), "--objective", "new objective", "--dry-run", "--json")
			if (err != nil) != claim {
				t.Fatalf("%v %s", err, out)
			}
			var preview issueEditPreview
			if err := json.Unmarshal([]byte(out), &preview); err != nil {
				t.Fatal(err, out)
			}
			if preview.Next != fmt.Sprintf("swarm issue approve %d", i.Number) || !preview.DigestChanged || !strings.Contains(preview.Diff, "-old objective\n+new objective\n") {
				t.Fatalf("%+v", preview)
			}
			after, _, err := f.manager.Store().Load(ctx, i.Number)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("state changed", err)
			}
			got, _ := f.tracker.GetIssue(ctx, i.Number)
			if r.writes != 0 || !reflect.DeepEqual(oldIssue, got) {
				t.Fatal("dry run wrote tracker")
			}
		})
	}
}

func TestIssueEditDiffContext(t *testing.T) {
	t.Parallel()
	want := "--- a/body\n+++ b/body\n@@ -1 +1 @@\n-old\n+new\n"
	if got := issueEditDiff("old\n", "new\n"); got != want {
		t.Fatalf("%q", got)
	}
	var body strings.Builder
	for n := 0; n < 30; n++ {
		fmt.Fprintf(&body, "line %d\n", n)
	}
	before := body.String()
	after := strings.Replace(strings.Replace(before, "line 2\n", "first change\n", 1), "line 25\n", "second change\n", 1)
	diff := issueEditDiff(before, after)
	if strings.Count(diff, "@@ -") != 2 || !strings.Contains(diff, "-line 2\n+first change\n") || !strings.Contains(diff, "-line 25\n+second change\n") {
		t.Fatal(diff)
	}
	large := issueEditDiff(strings.Repeat("a\n", 3000), strings.Repeat("b\n", 3000))
	if strings.Count(large, "-a\n") != 3000 || strings.Count(large, "+b\n") != 3000 {
		t.Fatal("large diff omitted content")
	}
}

func worktreeBranch(t *testing.T, f *cliFixture, issue int) string {
	t.Helper()
	out, err := gitfixture.Command(t, "", "-C", workspace.WorktreePath(f.root, issue), "symbolic-ref", "--short", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("worktree branch: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// A title edit after the first claim leaves the recorded task branch in place,
// so claim and work reuse the original worktree instead of refusing it.
func TestIssueEditTitleEditRecordedBranch(t *testing.T) {
	t.Parallel()
	for _, planned := range []bool{false, true} {
		t.Run(fmt.Sprintf("planned=%v", planned), func(t *testing.T) {
			f := newCLIFixture(t)
			issue := f.create(t, "agent")
			n := strconv.Itoa(issue)
			f.must(t, "issue", "approve", n)
			f.must(t, "issue", "claim", n, "--agent", "mock")
			original := workspace.BranchName(issue, "Approved task")
			if got := f.state(t, issue).Branch; got != original {
				t.Fatalf("claim recorded %q, want %q", got, original)
			}
			if planned {
				f.must(t, "issue", "work", n, "--agent", "mock", "--phase", "plan", "--progress=false")
				if len(f.state(t, issue).Artifacts) == 0 {
					t.Fatal("plan did not record artifacts")
				}
			}
			f.must(t, "issue", "release", n)
			preview := f.must(t, "issue", "edit", n, "--title", "Renamed task", "--dry-run")
			if !strings.Contains(preview, "Task branch: "+original+" (task branch stays as recorded") {
				t.Fatalf("dry run lacks branch notice:\n%s", preview)
			}
			f.must(t, "issue", "edit", n, "--title", "Renamed task")
			f.must(t, "issue", "approve", n)
			out := f.must(t, "issue", "claim", n, "--agent", "mock")
			if !strings.Contains(out, "Branch: "+original) {
				t.Fatalf("claim used another branch:\n%s", out)
			}
			if got := worktreeBranch(t, f, issue); got != original {
				t.Fatalf("worktree on %q, want %q", got, original)
			}
			f.must(t, "issue", "work", n, "--agent", "mock", "--headless")
			st := f.state(t, issue)
			if st.Branch != original || st.HeadSHA == "" || worktreeBranch(t, f, issue) != original {
				t.Fatalf("work moved off the recorded branch: %q", st.Branch)
			}
			renamed := workspace.BranchName(issue, "Renamed task")
			if out, err := gitfixture.Command(t, "", "-C", f.root, "branch", "--list", renamed).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "" {
				t.Fatalf("created replacement branch %q: %s %v", renamed, out, err)
			}
		})
	}
}

// A checkpoint dropped by reapproval keeps its branch through a title edit:
// the next claim reserves the recovery branch and staging consumes it.
func TestIssueEditTitleEditRecordedBranchDroppedCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCLIFixture(t)
	issue := f.create(t, "agent")
	n := strconv.Itoa(issue)
	f.must(t, "issue", "approve", n)
	f.must(t, "issue", "claim", n, "--agent", "mock")
	st := f.state(t, issue)
	original := st.Branch
	f.manager.BindClaim(issue, st.Lease.ClaimID)
	if _, err := f.manager.RecordCheckpoint(ctx, issue, "alice", original, st.BaseSHA); err != nil {
		t.Fatal(err)
	}
	f.must(t, "issue", "release", n)
	f.must(t, "issue", "edit", n, "--title", "Renamed task")
	if out, err := gitfixture.Command(t, "", "-C", f.root, "commit", "--allow-empty", "-m", "new base").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v %s", err, out)
	}
	f.must(t, "issue", "approve", n)
	approved := f.state(t, issue)
	if approved.DroppedCheckpoint == nil || approved.DroppedCheckpoint.Branch != original || approved.Branch != "" {
		t.Fatalf("approval did not retain recovery identity: %+v", approved.DroppedCheckpoint)
	}
	raw := f.must(t, "issue", "edit", n, "--objective", "Exercise the lifecycle again", "--title", "Renamed again", "--dry-run", "--json")
	var preview issueEditPreview
	if err := json.Unmarshal([]byte(raw), &preview); err != nil || preview.TaskBranch != original {
		t.Fatalf("preview branch %q, want %q: %v", preview.TaskBranch, original, err)
	}
	f.must(t, "issue", "claim", n, "--agent", "mock")
	claimed := f.state(t, issue)
	if claimed.Branch != original || claimed.DroppedCheckpoint == nil {
		t.Fatalf("claim reserved %q, want %q", claimed.Branch, original)
	}
	if got := worktreeBranch(t, f, issue); got != original {
		t.Fatalf("worktree on %q, want %q", got, original)
	}
	active := filepath.Join(workspace.WorktreePath(f.root, issue), ".swarm", "active")
	for name, body := range map[string]string{"PLAN.md": "# Plan\n", "TEST_PLAN.md": "# Tests\n"} {
		if err := os.WriteFile(filepath.Join(active, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.must(t, "issue", "stage", n, "--phase", "plan", "--harness", "claude", "--model", "test")
	f.must(t, "issue", "review-plan", n, "--agent", "mock")
	if err := os.WriteFile(filepath.Join(workspace.WorktreePath(f.root, issue), "feature.txt"), []byte("shipped\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.must(t, "issue", "stage", n, "--phase", "implement", "--harness", "claude", "--model", "test")
	staged := f.state(t, issue)
	if staged.Branch != original || staged.DroppedCheckpoint != nil || staged.HeadSHA == "" {
		t.Fatalf("stage did not consume recovery on %q: branch=%q dropped=%v", original, staged.Branch, staged.DroppedCheckpoint)
	}
}

func TestIssueEditDryRunRecordedBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, state string
		args        []string
		notice      bool
	}{
		{"recorded", "released", []string{"--title", "new title"}, true},
		{"missing", "approved", []string{"--title", "new title"}, false},
		{"same title", "released", []string{"--objective", "new objective"}, false},
		{"active claim", "active", []string{"--title", "new title"}, true},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%v", tc.name, asJSON), func(t *testing.T) {
				f, i, r := newEditFixture(t)
				ctx := context.Background()
				if _, err := f.manager.ApproveTask(ctx, i.Number, "alice"); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				f.manager.SetNowFunc(func() time.Time { return now })
				if tc.state != "approved" {
					if _, err := f.manager.Acquire(ctx, i.Number, "alice", "mock", "plan", time.Hour, 3); err != nil {
						t.Fatal(err)
					}
				}
				if tc.state == "released" {
					if _, err := f.manager.Release(ctx, i.Number, "alice", "test"); err != nil {
						t.Fatal(err)
					}
				}
				before, _, err := f.manager.Store().Load(ctx, i.Number)
				if err != nil {
					t.Fatal(err)
				}
				oldIssue, _ := f.tracker.GetIssue(ctx, i.Number)
				args := append([]string{fmt.Sprint(i.Number), "--dry-run"}, tc.args...)
				if asJSON {
					args = append(args, "--json")
				}
				out, err := runEdit(f, r, now, args...)
				if (err != nil) != (tc.state == "active") {
					t.Fatalf("%v %s", err, out)
				}
				branch := workspace.BranchName(i.Number, "title")
				if asJSON {
					var preview issueEditPreview
					if err := json.Unmarshal([]byte(out), &preview); err != nil {
						t.Fatal(err, out)
					}
					if tc.notice != (preview.TaskBranch == branch && strings.Contains(preview.TaskBranchNote, "stays as recorded")) {
						t.Fatalf("%+v", preview)
					}
					if !tc.notice && (preview.TaskBranch != "" || preview.TaskBranchNote != "") {
						t.Fatalf("unexpected notice %+v", preview)
					}
				} else if strings.Contains(out, "Task branch: "+branch+" (task branch stays as recorded") != tc.notice || (!tc.notice && strings.Contains(out, "Task branch:")) {
					t.Fatal(out)
				}
				after, _, err := f.manager.Store().Load(ctx, i.Number)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatal("state changed", err)
				}
				got, _ := f.tracker.GetIssue(ctx, i.Number)
				if r.writes != 0 || !reflect.DeepEqual(oldIssue, got) {
					t.Fatal("dry run wrote tracker")
				}
			})
		}
	}
}

func TestIssueEditDependencyReapproval(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			f, dependent, recorder := newEditFixture(t)
			ctx := t.Context()
			old, err := f.tracker.CreateIssue(ctx, "Obsolete prerequisite", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			done, err := f.tracker.CreateIssue(ctx, "Completed prerequisite", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.tracker.CloseIssueCompleted(ctx, done.Number); err != nil {
				t.Fatal(err)
			}
			done, err = f.tracker.GetIssue(ctx, done.Number)
			if err != nil {
				t.Fatal(err)
			}
			number := strconv.Itoa(dependent.Number)
			if out, err := runEdit(f, recorder, time.Now(), number, fmt.Sprintf("--depends-on=%d", old.Number)); err != nil {
				t.Fatalf("set dependency: %v %s", err, out)
			}
			f.must(t, "issue", "approve", number)
			before := f.state(t, dependent.Number)
			updated, err := f.tracker.GetIssue(ctx, dependent.Number)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.tracker.UpdateIssueBody(ctx, dependent.Number, strings.Replace(updated.Body, "old objective", "stale objective", 1)); err != nil {
				t.Fatal(err)
			}
			if _, err := f.manager.Acquire(ctx, dependent.Number, "alice", "mock", "plan", time.Hour, 1); !errors.Is(err, lease.ErrDependenciesUnmet) {
				t.Fatalf("original dependency should block: %v", err)
			}
			flag := "--depends-on="
			var want []int
			if replace {
				flag += strconv.Itoa(done.Number)
				want = []int{done.Number}
			}
			recorder.writes = 0
			if out, err := runEdit(f, recorder, time.Now(), number, flag); err != nil {
				t.Fatalf("edit dependency: %v %s", err, out)
			}
			current, err := f.tracker.GetIssue(ctx, dependent.Number)
			if err != nil {
				t.Fatal(err)
			}
			wu, err := contract.ParseWorkUnitFromIssue(current.Number, current.Title, current.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(wu.DependsOn, want) || slices.Contains(current.Labels, "swarm:ready") || recorder.writes != 3 {
				t.Fatalf("edited dependencies=%v labels=%v writes=%d", wu.DependsOn, current.Labels, recorder.writes)
			}
			if got := f.state(t, dependent.Number); !reflect.DeepEqual(before, got) {
				t.Fatal("edit changed the approval ledger")
			}
			if err := f.tracker.AddLabels(ctx, dependent.Number, []string{"swarm:ready"}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(f.root, ".swarm", "local-tracker", "state.json")
			trackerBefore, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.manager.Acquire(ctx, dependent.Number, "alice", "mock", "plan", time.Hour, 1); !errors.Is(err, lease.ErrApprovalRequired) {
				t.Fatalf("ready label restored a stale approval: %v", err)
			}
			trackerAfter, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(trackerBefore, trackerAfter) || !reflect.DeepEqual(before, f.state(t, dependent.Number)) {
				t.Fatalf("rejected claim changed tracker or ledger: %v", err)
			}
			f.must(t, "issue", "approve", number)
			if got := f.state(t, dependent.Number); got.TaskDigest != contract.DigestWorkUnit(wu) {
				t.Fatalf("approval digest: %s", got.TaskDigest)
			}
			if _, err := f.manager.Acquire(ctx, dependent.Number, "alice", "mock", "plan", time.Hour, 1); err != nil {
				t.Fatal(err)
			}
			for _, issue := range []*tracker.Issue{old, done} {
				got, err := f.tracker.GetIssue(ctx, issue.Number)
				if err != nil || !reflect.DeepEqual(got, issue) {
					t.Fatalf("prerequisite #%d changed: %v", issue.Number, err)
				}
			}
		})
	}
}

func policyRefreshCLIOrigin(t *testing.T, root string) string {
	t.Helper()
	origin := filepath.Join(t.TempDir(), "origin.git")
	prGit(t, root, "init", "--bare", "--initial-branch=main", origin)
	prGit(t, root, "remote", "add", "origin", origin)
	prGit(t, root, "push", "origin", "HEAD:refs/heads/main")
	return origin
}

func runPolicyRefreshFixture(f *cliFixture, tr tracker.Tracker, args ...string) (string, error) {
	cmd := f.command(&RootOptions{RepoRoot: f.root, trackerOverride: tr})
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(append([]string{"issue", "refresh"}, args...))
	err := cmd.Execute()
	return output.String(), err
}

func TestPolicyRefreshSelected(t *testing.T) {
	t.Parallel()
	f, issue, recording := newEditFixture(t)
	ctx := context.Background()
	policyRefreshCLIOrigin(t, f.root)
	n := strconv.Itoa(issue.Number)
	if _, err := f.manager.ApproveTask(ctx, issue.Number, "alice"); err != nil {
		t.Fatal(err)
	}
	other := f.create(t, "agent")
	if _, err := f.manager.ApproveTask(ctx, other, "alice"); err != nil {
		t.Fatal(err)
	}
	otherNumber := strconv.Itoa(other)
	beforeClaim, err := runPolicyRefreshFixture(f, recording, otherNumber, "--json")
	var otherReport policyRefreshOutput
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(beforeClaim), &otherReport); err != nil || otherReport.Expect == "" {
		t.Fatalf("preview before claim: %v %s", err, beforeClaim)
	}
	claim, err := f.manager.Acquire(ctx, other, "alice", "mock", "plan", time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, claimRevision, err := f.manager.Store().Load(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runPolicyRefreshFixture(f, recording, otherNumber, "--apply", "--expect", otherReport.Expect); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("live claim was not fenced: %v", err)
	}
	_, afterClaim, err := f.manager.Store().Load(ctx, other)
	if err != nil || claimRevision != afterClaim || f.state(t, other).Lease.ClaimID != claim.Lease.ClaimID {
		t.Fatalf("refusal changed the live claim: %v", err)
	}
	if _, err := f.manager.Release(ctx, other, "alice", "fixture complete"); err != nil {
		t.Fatal(err)
	}
	// Make the work item and committed policy differ from their recorded approvals.
	if _, err := f.tracker.UpdateIssueBody(ctx, issue.Number, strings.Replace(issue.Body, "old objective", "new objective", 1)+"\n### Base Branch\n\nrelease\n"); err != nil {
		t.Fatal(err)
	}
	name := ".swarm/config.yaml"
	file := filepath.Join(f.root, name)
	config, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	upstream := strings.Replace(string(config), "default_gate: agent", "default_gate: human", 1)
	if upstream == string(config) {
		t.Fatal("fixture has no default agent gate")
	}
	upstream = strings.Replace(upstream, "default_agent: codex", "default_agent: claude", 1)
	if err := os.WriteFile(file, []byte(upstream), 0o644); err != nil {
		t.Fatal(err)
	}
	prGit(t, f.root, "add", name)
	prGit(t, f.root, "commit", "-m", "upstream policy")
	prGit(t, f.root, "push", "origin", "HEAD:refs/heads/main", "HEAD:refs/heads/release")
	if err := os.WriteFile(file, []byte("tracker: unsupported-dirty-candidate\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(tr tracker.Tracker, args ...string) (string, error) {
		return runPolicyRefreshFixture(f, tr, args...)
	}
	preview := func() policyRefreshOutput {
		t.Helper()
		out, err := run(recording, n, "--json")
		var report policyRefreshOutput
		if err != nil {
			t.Fatalf("preview: %v: %s", err, out)
		}
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatalf("preview JSON: %v: %s", err, out)
		}
		return report
	}
	before, rev, err := f.manager.Store().Load(ctx, issue.Number)
	if err != nil {
		t.Fatal(err)
	}
	report := preview()
	if report.Classification != "stale-approval" || report.Expect == "" || report.IssueRevision == "" ||
		!report.TaskEdited || report.Approved.Gate != contract.GateAgent || report.Target.Gate != contract.GateHuman ||
		report.Approved.Base == report.Target.Base || report.Approved.Policy == report.Target.Policy ||
		report.Approved.Branch != "" || report.Target.Branch != "release" ||
		report.Approved.Tree == report.Target.Tree || !reflect.DeepEqual(report.ChangedPaths, []string{name}) ||
		len(report.ApprovedRoutes) != 4 || len(report.TargetRoutes) != 4 || report.ApprovedRoutes[2].Entry == report.TargetRoutes[2].Entry || report.Checkpoint != "none" {
		t.Fatalf("unexpected diff: %+v", report)
	}
	text, err := run(recording, n)
	if err != nil || !strings.Contains(text, "Plan gate: agent -> human") || !strings.Contains(text, "Expect: "+report.Expect) {
		t.Fatalf("text diff: %v\n%s", err, text)
	}

	for _, attempt := range []struct {
		tracker tracker.Tracker
		args    []string
	}{
		{recording, []string{n, "--apply"}},
		{recording, []string{n, "--expect", report.Expect}},
		{recording, []string{n, "--apply", "--expect", report.Expect + "x"}},
		{recording, []string{strconv.Itoa(other), "--apply", "--expect", report.Expect}},
		{f.tracker.WithUser("outsider", "NONE"), []string{n, "--apply", "--expect", report.Expect}},
		{recording, []string{n, "--apply", "--expect", report.Expect, "--fork"}},
	} {
		if output, err := run(attempt.tracker, attempt.args...); err == nil {
			t.Fatalf("unsafe apply succeeded: %v: %s", attempt.args, output)
		}
	}
	update, err := f.tracker.GetIssue(ctx, issue.Number)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tracker.UpdateIssueBody(ctx, issue.Number, update.Body+"\n<!-- revised -->\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := run(recording, n, "--apply", "--expect", report.Expect); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("body edit was not fenced: %v", err)
	}
	report = preview()
	prGit(t, f.root, "commit", "--allow-empty", "-m", "advance selected upstream branch")
	prGit(t, f.root, "push", "origin", "HEAD:refs/heads/release")
	if _, err := run(recording, n, "--apply", "--expect", report.Expect); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("target change was not fenced: %v", err)
	}
	after, currentRev, err := f.manager.Store().Load(ctx, issue.Number)
	if err != nil || !bytes.Equal(before, after) || rev != currentRev || recording.writes != 0 {
		t.Fatalf("preview or refusal mutated state: %v, projection writes=%d", err, recording.writes)
	}

	report = preview()
	text, err = run(recording, n, "--apply", "--expect", report.Expect)
	if err != nil || !strings.Contains(text, "refreshed") {
		t.Fatalf("apply: %v\n%s", err, text)
	}
	saved := f.state(t, issue.Number)
	if saved.BaseSHA != report.Target.Base || saved.TaskDigest != report.Target.Task || saved.EffectiveGate != contract.GateHuman || saved.BaseBranch != "release" {
		t.Fatalf("apply did not write expected approval: %+v", saved)
	}
	latest, err := f.tracker.GetIssue(ctx, issue.Number)
	if err != nil || latest.Body != update.Body+"\n<!-- revised -->\n" || latest.Title != update.Title {
		t.Fatalf("refresh changed issue contents: %+v %v", latest, err)
	}
}

func TestPolicyRefreshInventory(t *testing.T) {
	t.Parallel()
	f := newCLIFixture(t)
	ctx := context.Background()
	setFixtureTracker(t, f.root, "github")
	prGit(t, f.root, "add", ".swarm/config.yaml")
	prGit(t, f.root, "commit", "-m", "configure GitHub tracker")
	origin := policyRefreshCLIOrigin(t, f.root)
	base := prGit(t, f.root, "rev-parse", "HEAD")
	// Carry network-shaped Git operations to the bare fixture through Git's SSH
	// frontend, without opening a network connection.
	ssh := filepath.Join(t.TempDir(), "fixture-ssh")
	script := "#!/bin/sh\nfor arg do last=$arg; done\ncase \"$last\" in\n" +
		"  git-upload-pack\\ *) exec git upload-pack " + strconv.Quote(origin) + " ;;\n" +
		"  git-receive-pack\\ *) exec git receive-pack " + strconv.Quote(origin) + " ;;\n" +
		"  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(ssh, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	prGit(t, f.root, "config", "core.sshCommand", ssh)
	prGit(t, f.root, "config", "ssh.variant", "simple")
	prGit(t, f.root, "remote", "set-url", "origin", "git@github.com:octo/swarm.git")
	store := trustedLedgerStore(t, f.root, "")
	type fixtureRow struct {
		kind, action string
		issue        *tracker.Issue
		state        *lease.IssueState
		revision     string
	}
	rows := []fixtureRow{
		{kind: "current", action: "no action required"},
		{kind: "stale-approval", action: "swarm issue refresh %d"},
		{kind: "active-claim", action: "swarm issue status %d"},
		{kind: "stale-checkpoint", action: "swarm issue refresh %d"},
		{kind: "merged-submission", action: "swarm issue reconcile %d"},
		{kind: "unverifiable", action: "swarm issue status %d"},
		{kind: "unverifiable", action: "swarm issue status %d"}, // spoofed PR
	}
	const pullURL = "https://github.com/octo/swarm/pull/"
	for i := range rows {
		row := &rows[i]
		issue, err := f.tracker.CreateIssue(ctx, fmt.Sprintf("fixture %d", i), testPRRefreshWorkUnit, []string{"swarm:ready", "swarm:merged"})
		if err != nil {
			t.Fatal(err)
		}
		state, err := f.manager.ApproveTask(ctx, issue.Number, "alice")
		if err != nil {
			t.Fatal(err)
		}
		row.issue, row.state = issue, state
		if i > 0 {
			row.action = fmt.Sprintf(row.action, issue.Number)
		}
	}
	rows[1].state.Lease.Status, rows[1].state.Lease.ExpiresAt = "active", time.Now().Add(-time.Hour)
	rows[2].state.Lease.Status, rows[2].state.Lease.ExpiresAt = "active", time.Now().Add(time.Hour)
	rows[2].state.Lease.ClaimID = "still-running"
	prGit(t, f.root, "switch", "-c", "task")
	prGit(t, f.root, "commit", "--allow-empty", "-m", "checkpoint")
	head := prGit(t, f.root, "rev-parse", "HEAD")
	prGit(t, f.root, "push", "origin", "HEAD:refs/heads/task", "HEAD:"+store.Layout().CheckpointRef(rows[3].issue.Number, head))
	rows[3].state.HeadSHA, rows[3].state.Branch = head, "task"
	for i, number := range map[int]int{4: 40, 6: 60} {
		row := &rows[i]
		row.state.PRNumber, row.state.PRURL, row.state.Branch, row.state.HeadSHA = number, pullURL+strconv.Itoa(number), "task", head
		row.state.Lease.Status, row.state.Lease.Phase = "completed", "submitted"
		row.issue.State = "closed"
	}
	rows[5].state.BaseSHA = strings.Repeat("a", 40)
	prGit(t, f.root, "switch", "main")
	configPath := filepath.Join(f.root, ".swarm/config.yaml")
	cfg, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	newConfig := strings.Replace(string(cfg), "default_agent: codex", "default_agent: claude", 1)
	if newConfig == string(cfg) {
		t.Fatal("fixture lacks Codex default")
	}
	if err := os.WriteFile(configPath, []byte(newConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	prGit(t, f.root, "add", ".swarm/config.yaml")
	prGit(t, f.root, "commit", "-m", "committed route change")
	prGit(t, f.root, "push", "origin", "HEAD:refs/heads/main")
	target := prGit(t, f.root, "rev-parse", "HEAD")
	rows[0].state, err = f.manager.ApproveTask(ctx, rows[0].issue.Number, "alice")
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		row := &rows[i]
		raw, err := json.Marshal(row.state)
		if err != nil {
			t.Fatal(err)
		}
		row.revision, err = store.CompareAndSwap(ctx, row.issue.Number, "", raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	forgedPolicy := strings.Replace(newConfig, "default_agent: claude", "default_agent: invalid-dirty-agent", 1)
	if err := os.WriteFile(configPath, []byte(forgedPolicy), 0o644); err != nil {
		t.Fatal(err)
	}
	writes, forkRepo := 0, false
	issueResponse := func(issue *tracker.Issue) map[string]any {
		return map[string]any{
			"number": issue.Number, "title": issue.Title, "body": issue.Body, "state": issue.State,
			"author_association": "OWNER", "user": map[string]string{"login": "alice"},
			"labels": []map[string]string{{"name": "swarm:ready"}, {"name": "swarm:merged"}},
		}
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != "GET" {
			writes++
		}
		encode := func(data any) { _ = json.NewEncoder(w).Encode(data) }
		switch r.URL.Path {
		case "/repos/octo/swarm":
			encode(map[string]any{"full_name": "octo/swarm", "fork": forkRepo})
		case "/user":
			encode(map[string]string{"login": "alice", "type": "User"})
		case "/repos/octo/swarm/collaborators/alice/permission":
			encode(map[string]string{"permission": "write"})
		case "/repos/octo/swarm/issues":
			if r.URL.Query().Get("state") != "all" {
				t.Errorf("inventory filtered out closed issues: %v", r.URL.Query())
			}
			list := []map[string]any{{"number": 90, "title": "Unrelated issue"}, {"number": 91, "pull_request": map[string]string{"url": "fixture"}}}
			for i := len(rows) - 1; i >= 0; i-- {
				list = append(list, issueResponse(rows[i].issue))
			}
			encode(list)
		case "/repos/octo/swarm/pulls/40", "/repos/octo/swarm/pulls/60":
			number, repo := 40, "octo/swarm"
			if strings.HasSuffix(r.URL.Path, "/60") {
				number, repo = 60, "fork/swarm"
			}
			encode(map[string]any{
				"number": number, "html_url": pullURL + strconv.Itoa(number), "state": "closed", "merged": true,
				"head": map[string]any{"ref": "task", "sha": head, "repo": map[string]string{"full_name": repo}},
				"base": map[string]any{"ref": "main", "sha": base, "repo": map[string]string{"full_name": "octo/swarm"}},
			})
		case fmt.Sprintf("/repos/octo/swarm/issues/comments/%d", rows[3].state.ProjectionCommentID):
			if r.Method != "PATCH" {
				t.Errorf("unexpected comment method %s", r.Method)
			}
			encode(map[string]any{"id": 1003})
		default:
			for _, row := range rows {
				path := "/repos/octo/swarm/issues/" + strconv.Itoa(row.issue.Number)
				switch r.URL.Path {
				case path:
					encode(issueResponse(row.issue))
					return
				case path + "/comments":
					if r.Method == "POST" {
						encode(map[string]any{"id": 111})
					} else {
						encode([]map[string]any{{"id": 1, "body": "false merged and ready claim in a comment"}})
					}
					return
				}
			}
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client, err := api.NewRESTClient(api.ClientOptions{Host: "github.com", AuthToken: "test-token", Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		resp := rec.Result()
		resp.Request = req
		return resp, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	tr := tracker.NewGitHubTrackerWithClient("octo", "swarm", client)
	run := func(args ...string) (string, error) {
		cmd := f.command(&RootOptions{RepoRoot: f.root, githubTrackerFunc: func(string) (tracker.Tracker, error) { return tr, nil }})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	refSnapshot := func() string { return prGit(t, origin, "for-each-ref", "--format=%(refname) %(objectname)") }
	beforeRefs := refSnapshot()
	out, err := run("repo", "policy-status", "--json")
	if err != nil {
		t.Fatalf("inventory: %v\n%s", err, out)
	}
	var report []policyRefreshOutput
	if err := json.Unmarshal([]byte(out), &report); err != nil || len(report) != len(rows) {
		t.Fatalf("inventory JSON: %v\n%s", err, out)
	}
	for i, got := range report {
		want := rows[i]
		t.Logf("issue %d %s at ledger %s, next %q", got.Issue, got.Classification, got.LedgerRevision, got.Action)
		if got.Issue != want.issue.Number || got.Action != want.action || got.Classification != want.kind || got.LedgerRevision != want.revision {
			t.Fatalf("row %d: %+v (want %d, %s, %s at %s)", i, got, want.issue.Number, want.kind, want.action, want.revision)
		}
	}
	if report[0].Target.Base != target || report[1].Approved.Base != base ||
		!reflect.DeepEqual(report[1].ChangedPaths, []string{".swarm/config.yaml"}) ||
		len(report[1].ApprovedRoutes) != 4 || len(report[1].TargetRoutes) != 4 ||
		report[1].ApprovedRoutes[2].Entry == report[1].TargetRoutes[2].Entry ||
		report[3].CheckpointHead != head || !report[3].CheckpointRetained || report[4].PRStatus != "merged" ||
		writes != 0 || refSnapshot() != beforeRefs {
		t.Fatalf("unexpected inventory facts or mutation: %+v (writes=%d)", report, writes)
	}
	t.Logf("committed developer route %s -> %s", report[1].ApprovedRoutes[2].Entry, report[1].TargetRoutes[2].Entry)
	n := strconv.Itoa(rows[3].issue.Number)
	if _, err := run("issue", "refresh", strconv.Itoa(rows[4].issue.Number), "--apply", "--expect", report[3].Expect); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("linked PR was not refused: %v", err)
	}
	forkRepo = true
	if _, err := run("issue", "refresh", n); err == nil || !strings.Contains(err.Error(), "verified non-fork") {
		t.Fatalf("fork repository admitted: %v", err)
	}
	forkRepo = false
	out, err = run("issue", "refresh", n, "--apply", "--expect", report[3].Expect)
	if err != nil || !strings.Contains(out, "refreshed") {
		t.Fatalf("Git ledger apply: %v\n%s", err, out)
	}
	afterRefs := strings.Replace(beforeRefs, store.Layout().StateRef(rows[3].issue.Number)+" "+rows[3].revision, store.Layout().StateRef(rows[3].issue.Number)+" "+prGit(t, origin, "rev-parse", store.Layout().StateRef(rows[3].issue.Number)), 1)
	if refSnapshot() != afterRefs || beforeRefs == afterRefs || writes != 1 {
		t.Fatalf("refresh changed more than its ledger ref and projection: writes=%d", writes)
	}
	oldWrites := writes
	out, err = run("issue", "refresh", n, "--apply", "--expect", report[3].Expect)
	if err != nil || !strings.Contains(out, "unchanged") || writes != oldWrites || refSnapshot() != afterRefs {
		t.Fatalf("Git ledger retry: %v\n%s", err, out)
	}
}

const testPRRefreshWorkUnit = "### Objective\n\nRun the policy fixture\n\n### Constraints\n\n- Preserve checkpoints\n\n### Acceptance Criteria\n\n- Show status\n\n### Workflow\n\nfeature\n"

func TestCLIRoadmapRevisionApprovalAndWork(t *testing.T) {
	f := newCLIFixture(t)
	ctx := t.Context()
	policyRefreshCLIOrigin(t, f.root)
	file := filepath.Join(f.root, "roadmap.yaml")
	commit := func(text string) string {
		t.Helper()
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		prGit(t, f.root, "add", "roadmap.yaml")
		prGit(t, f.root, "commit", "-m", "published roadmap")
		prGit(t, f.root, "push", "origin", "HEAD:main")
		return strings.TrimSpace(prGit(t, f.root, "rev-parse", "HEAD"))
	}
	base := `- id: child
  title: Original task
  objective: Implement original behavior
  acceptance: [Original works]
  expected_writes: [old.go]
`
	commit(base)
	f.must(t, "repo", "plan", "--from", file, "--apply")
	after := `- id: sibling
  title: New prerequisite
  objective: Complete prerequisite
  acceptance: [Prerequisite works]
- id: child
  title: Revised task
  objective: Implement revised behavior
  acceptance: [Revised works]
  expected_writes: [new.go]
  depends_on: [1]
`
	oid := commit(after)
	opts := []string{"repo", "plan", "--from", "roadmap.yaml", "--revision", oid}
	preview := f.must(t, append(slices.Clone(opts), "--json")...)
	var report struct{ Report workflow.ProjectPlanReport }
	if err := json.Unmarshal([]byte(preview), &report); err != nil || len(report.Report.RevisionDeltas) != 2 {
		t.Fatalf("preview: %v %s", err, preview)
	}
	child := report.Report.RevisionDeltas[1].Issue.Number
	n := strconv.Itoa(child)
	if _, err := f.run(append(slices.Clone(opts), "--apply", "--ready", "--expect-preview", report.Report.PreviewDigest)...); err == nil {
		t.Fatal("accepted --ready with reviewed apply")
	}
	f.must(t, append(slices.Clone(opts), "--apply", "--expect-preview", report.Report.PreviewDigest)...)
	draft := f.state(t, child)
	if draft.Roadmap == nil || draft.BaseSHA != "" {
		t.Fatalf("expected a bound draft without an approved base: %+v", draft)
	}
	trackerBefore, err := f.tracker.GetIssue(ctx, child)
	if err != nil {
		t.Fatal(err)
	}
	original, err := contract.ParseWorkUnitFromIssue(child, trackerBefore.Title, trackerBefore.Body)
	if err != nil || !slices.Equal(original.Acceptance, []string{"Original works"}) ||
		!slices.Equal(original.ExpectedWrites, []string{"old.go"}) || len(original.DependsOn) != 0 {
		t.Fatalf("expected the original tracker contract: %+v %v", original, err)
	}
	issues, err := f.tracker.ListIssues(ctx, tracker.IssueFilter{State: "open"})
	if err != nil {
		t.Fatal(err)
	}
	siblingIndex := slices.IndexFunc(issues, func(issue *tracker.Issue) bool {
		return issue.Title == "New prerequisite"
	})
	if siblingIndex < 0 {
		t.Fatal("missing published prerequisite")
	}
	sibling := issues[siblingIndex].Number

	store := f.manager.Store()
	_, revBefore, err := store.Load(ctx, child)
	if err != nil {
		t.Fatal(err)
	}
	linted := f.must(t, "issue", "lint", n, "--json")
	var lint struct {
		Status   string            `json:"status"`
		WorkUnit contract.WorkUnit `json:"work_unit"`
	}
	if err := json.Unmarshal([]byte(linted), &lint); err != nil || lint.Status != "valid" ||
		!slices.Equal(lint.WorkUnit.Acceptance, []string{"Revised works"}) ||
		!slices.Equal(lint.WorkUnit.ExpectedWrites, []string{"new.go"}) ||
		!slices.Equal(lint.WorkUnit.DependsOn, []int{sibling}) {
		t.Fatalf("lint did not resolve the revised contract: %v %s", err, linted)
	}
	trackerAfter, err := f.tracker.GetIssue(ctx, child)
	if err != nil || !reflect.DeepEqual(trackerAfter, trackerBefore) {
		t.Fatalf("lint changed tracker issue: %v before=%+v after=%+v", err, trackerBefore, trackerAfter)
	}
	_, revAfter, err := store.Load(ctx, child)
	if err != nil || revAfter != revBefore {
		t.Fatalf("lint changed the child ledger revision: %v before=%q after=%q", err, revBefore, revAfter)
	}

	parent := strconv.Itoa(draft.Roadmap.Parent)
	for _, args := range [][]string{{n, "--json"}, {parent, "--json"}, {"--json"}} {
		out := f.must(t, append([]string{"issue", "status"}, args...)...)
		var status struct{ Issues []issueStatus }
		if err := json.Unmarshal([]byte(out), &status); err != nil {
			t.Fatalf("status %v: %v %s", args, err, out)
		}
		var sawChild, sawParent bool
		for _, entry := range status.Issues {
			switch entry.Issue.Number {
			case child:
				sawChild = true
				if entry.State.BaseSHA != "" || entry.RoadmapDraft == nil || entry.RoadmapDraft.Kind != lease.RoadmapNeedsApproval ||
					!reflect.DeepEqual(entry.RoadmapDraft.Binding, draft.Roadmap) ||
					entry.NextAction == nil || !strings.HasSuffix(strings.Join(entry.NextAction.Argv, " "), "issue approve "+n) {
					t.Fatalf("draft status: %s", out)
				}
			case draft.Roadmap.Parent:
				sawParent = true
				if entry.State.BaseSHA != "" || entry.State.RoadmapPublication == nil || entry.NextAction != nil ||
					entry.RoadmapDraft == nil || entry.RoadmapDraft.Kind != "roadmap_parent" {
					t.Fatalf("parent status: %s", out)
				}
			}
		}
		if sawChild != (args[0] != parent) || sawParent != (args[0] != n) {
			t.Fatalf("status %v did not include expected issues: %s", args, out)
		}
	}
	out := f.must(t, "issue", "refresh", n, "--json")
	var pendingApproval policyRefreshOutput
	if err := json.Unmarshal([]byte(out), &pendingApproval); err != nil ||
		pendingApproval.Action != "swarm issue approve "+n || pendingApproval.Expect != "" ||
		pendingApproval.Approved.Base != "" || pendingApproval.Target.Base != "" ||
		pendingApproval.RoadmapDraft == nil || !reflect.DeepEqual(pendingApproval.RoadmapDraft.Binding, draft.Roadmap) {
		t.Fatalf("refresh before initial approval: %v %s", err, out)
	}
	if _, err := f.run("issue", "refresh", n, "--apply", "--expect", report.Report.PreviewDigest); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("refresh apply before initial approval: %v", err)
	}
	if state := f.state(t, child); !reflect.DeepEqual(state, draft) {
		t.Fatalf("read-only commands changed the draft: %+v", state)
	}

	t.Run("unfinished publication", func(t *testing.T) {
		// The binding is durable before the final parent journal CAS. Inspect
		// the snapshot between those writes using the completed apply fixture.
		store := f.manager.Store()
		body, rev, err := store.Load(ctx, draft.Roadmap.Parent)
		if err != nil {
			t.Fatal(err)
		}
		journal := f.state(t, draft.Roadmap.Parent)
		journal.RoadmapPublication.Complete = false
		unfinished, err := json.Marshal(journal)
		if err != nil {
			t.Fatal(err)
		}
		rev, err = store.CompareAndSwap(ctx, draft.Roadmap.Parent, rev, unfinished)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := store.CompareAndSwap(ctx, draft.Roadmap.Parent, rev, body); err != nil {
				t.Fatal(err)
			}
		})
		out := f.must(t, "issue", "status", "--json")
		var status struct{ Issues []issueStatus }
		if err := json.Unmarshal([]byte(out), &status); err != nil {
			t.Fatal(err)
		}
		for number, kind := range map[int]string{child: "roadmap_draft_blocked", draft.Roadmap.Parent: "roadmap_parent_pending"} {
			if !slices.ContainsFunc(status.Issues, func(entry issueStatus) bool {
				return entry.Issue.Number == number && entry.RoadmapDraft != nil &&
					entry.RoadmapDraft.Kind == kind && entry.NextAction == nil
			}) {
				t.Fatalf("missing unfinished status for #%d: %s", number, out)
			}
		}
		out = f.must(t, "issue", "refresh", n, "--json")
		var refresh policyRefreshOutput
		if err := json.Unmarshal([]byte(out), &refresh); err != nil ||
			refresh.Action != "swarm issue status "+n || refresh.Expect != "" {
			t.Fatalf("refresh during publication: %v %s", err, out)
		}
	})

	if _, err := f.run("issue", "claim", n, "--agent", "mock"); err == nil {
		t.Fatal("bound task claimed without explicit approval")
	}
	if _, err := f.run("issue", "edit", n, "--objective", "tracker authority"); err == nil || !strings.Contains(err.Error(), "Git-authoritative") {
		t.Fatalf("bound issue edit: %v", err)
	}
	if _, err := f.tracker.UpdateIssueBody(ctx, child, "Human-edited tracker narrative"); err != nil {
		t.Fatal(err)
	}
	f.must(t, "issue", "approve", n)
	issue, err := f.tracker.GetIssue(ctx, child)
	if err != nil {
		t.Fatal(err)
	}
	st := f.state(t, child)
	effective, err := f.manager.ResolveWorkUnit(ctx, st, issue)
	if err != nil || st.TaskDigest != contract.DigestWorkUnit(effective) || !slices.Equal(effective.ExpectedWrites, []string{"new.go"}) {
		t.Fatalf("bound approval: %+v %v", effective, err)
	}
	if _, err := f.manager.Acquire(ctx, child, "alice", "mock", "plan", time.Hour, 1); !errors.Is(err, lease.ErrDependenciesUnmet) {
		t.Fatalf("bound prerequisite was bypassed: %v", err)
	}
	if err := f.tracker.CloseIssueCompleted(ctx, effective.DependsOn[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tracker.UpdateIssueBody(ctx, child, "Later tracker narrative"); err != nil {
		t.Fatal(err)
	}
	refreshed := f.must(t, "issue", "refresh", n, "--json")
	var refresh policyRefreshOutput
	if err := json.Unmarshal([]byte(refreshed), &refresh); err != nil || refresh.Expect == "" || refresh.Target.Task != st.TaskDigest || !refresh.ContentEdited {
		t.Fatalf("refresh lost the bound contract: %v %s", err, refreshed)
	}
	inventory := f.must(t, "repo", "policy-status", "--json")
	var rows []policyRefreshOutput
	if err := json.Unmarshal([]byte(inventory), &rows); err != nil {
		t.Fatalf("policy inventory: %v %s", err, inventory)
	}
	if !slices.ContainsFunc(rows, func(row policyRefreshOutput) bool {
		return row.Issue == child && row.Target.Task == st.TaskDigest && row.ContentEdited
	}) {
		t.Fatalf("inventory did not resolve the bound WorkUnit: %s", inventory)
	}

	if out := f.must(t, "issue", "status", n, "--json"); !strings.Contains(out, st.TaskDigest) {
		t.Fatalf("status lost recorded bound digest: %s", out)
	}
	tampered := *st
	altered := *st.Roadmap
	altered.Commit = strings.Repeat("0", 40)
	tampered.Roadmap = &altered
	if _, err := f.manager.ResolveWorkUnit(ctx, &tampered, issue); err == nil {
		t.Fatal("tampered binding fell back to issue body")
	}

	tampered.Roadmap = nil
	if _, err := f.manager.ResolveWorkUnit(ctx, &tampered, issue); err == nil || !strings.Contains(err.Error(), "missing its approved roadmap binding") {
		t.Fatalf("removed binding did not fail closed: %v", err)
	}
	objectless := t.TempDir()
	prGit(t, objectless, "init", "-b", "main")
	if _, err := lease.ResolveLedgerWorkUnit(ctx, objectless, st, issue); err == nil || !strings.Contains(err.Error(), oid) {
		t.Fatalf("missing Git object did not fail closed: %v", err)
	}

	// Move the trusted approval base independently of the roadmap revision.
	prGit(t, f.root, "commit", "--allow-empty", "-m", "advance approved policy base")
	prGit(t, f.root, "push", "origin", "HEAD:main")
	if _, err := f.run("issue", "refresh", n, "--apply", "--expect", refresh.Expect); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("stale policy preview applied: %v", err)
	}
	refreshed = f.must(t, "issue", "refresh", n, "--json")
	if err := json.Unmarshal([]byte(refreshed), &refresh); err != nil || refresh.Expect == "" || refresh.Target.Task != st.TaskDigest {
		t.Fatalf("new refresh preview: %v %s", err, refreshed)
	}
	f.must(t, "issue", "refresh", n, "--apply", "--expect", refresh.Expect)
	f.must(t, "issue", "refresh", n, "--apply", "--expect", refresh.Expect)
	if current := f.state(t, child); current.BaseSHA == st.BaseSHA || current.TaskDigest != st.TaskDigest || current.Roadmap.Commit != oid {
		t.Fatalf("refresh changed roadmap identity or failed to advance approval base: %+v", current)
	}
	eng, err := workflow.NewEngine(f.root, f.tracker)
	if err != nil {
		t.Fatal(err)
	}
	pre, err := eng.Preflight(ctx, workflow.WorkOptions{RepoRoot: f.root, IssueNumber: child, Phase: "plan", AgentName: "mock", InspectOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if pre.Issue.Body != "Later tracker narrative" || !slices.Equal(pre.WorkUnit.Acceptance, []string{"Revised works"}) || !slices.Equal(pre.WorkUnit.ExpectedWrites, []string{"new.go"}) {
		t.Fatalf("work preflight used stale issue body: %+v", pre.WorkUnit)
	}
	claimed := f.must(t, "issue", "claim", "--next", "--agent", "mock", "--json")
	var claim struct {
		IssueNumber int    `json:"issue_number"`
		Worktree    string `json:"worktree"`
	}
	if err := json.Unmarshal([]byte(claimed), &claim); err != nil || claim.IssueNumber != child {
		t.Fatalf("ready selection %v: %s", err, claimed)
	}
	bundle, err := os.ReadFile(filepath.Join(claim.Worktree, ".swarm", "active", "WORKUNIT.md"))
	if err != nil || !strings.Contains(string(bundle), "Revised works") || !strings.Contains(string(bundle), "new.go") || strings.Contains(string(bundle), "Later tracker narrative") {
		t.Fatalf("compiled bundle used wrong contract: %v %s", err, bundle)
	}
	if _, err := f.run("issue", "refresh", n, "--apply", "--expect", refresh.Expect); !errors.Is(err, lease.ErrClaimFence) {
		t.Fatalf("refresh did not fence claim: %v", err)
	}
}
