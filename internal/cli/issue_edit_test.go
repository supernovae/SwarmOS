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
