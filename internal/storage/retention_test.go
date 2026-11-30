package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/safefs"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/supernovae/swarmos/internal/storageuse"
	"github.com/supernovae/swarmos/internal/tracker"
)

func TestInventoryLocalAuthorityAndMissingRegistrations(t *testing.T) {
	opts := fixture(t)
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	opts.Repository = ""
	opts.SelectedRoot = repo
	opts.Backend = "local"
	storageFixtureTracker(t, opts.SelectedRoot, "local")
	state := filepath.Join(repo, ".swarm", "coordination", "issue-7.json")
	put(t, state, `{"lease":{"version":1,"issue_number":7,"status":"active","expires_at":"2000-01-01T00:00:00Z","claim_id":"must-never-appear"},"branch":"swarm/issue-7-test","pr_number":11}`)
	trackerPath := filepath.Join(repo, ".swarm", "local-tracker", "state.json")
	put(t, trackerPath, `{"pull_requests":{"11":{"number":11,"state":"closed","merged":true}}}`)
	calls := 0
	opts.Tracker = func(owner, root, backend string) (tracker.PullRequestVisitor, error) {
		calls++
		return tracker.NewLocalTracker(root), nil
	}
	beforeState, _ := os.Stat(state)
	beforeTracker, _ := os.Stat(trackerPath)
	snap, err := Scan(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("traversals=%d", calls)
	}
	found := map[string]bool{}
	for _, r := range snap.Resources {
		if r.Class == "issue-worktree" || r.Class == "pr-worktree" || r.Class == "code-branch" {
			found[r.Class] = true
			if r.Eligibility != "blocked" || r.Active == nil || !*r.Active {
				t.Fatalf("lost active state: %+v", r)
			}
			if strings.Contains(fmt.Sprint(r), "must-never-appear") {
				t.Fatal("claim token leaked")
			}
		}
	}
	for _, class := range []string{"issue-worktree", "pr-worktree", "code-branch"} {
		if !found[class] {
			t.Fatal("missing", class)
		}
	}
	afterState, _ := os.Stat(state)
	afterTracker, _ := os.Stat(trackerPath)
	if !beforeState.ModTime().Equal(afterState.ModTime()) || !beforeTracker.ModTime().Equal(afterTracker.ModTime()) {
		t.Fatal("state modified")
	}
	for _, dir := range []string{filepath.Dir(state), filepath.Dir(trackerPath)} {
		entries, _ := os.ReadDir(dir)
		if len(entries) != 1 {
			t.Fatal("created files", entries)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".swarm", "worktrees")); !os.IsNotExist(err) {
		t.Fatal("created missing worktree", err)
	}
}
func TestInventoryCachesDoNotTriggerPRTraversal(t *testing.T) {
	opts := fixture(t)
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	opts.Repository = ""
	opts.SelectedRoot = repo
	opts.Backend = "github"
	storageFixtureTracker(t, opts.SelectedRoot, "github")
	put(t, filepath.Join(opts.CacheRoot, "agent-build", "orphan", "go", "data"), "cache")
	probe := &cacheOnlyRemoteProbe{}
	opts.Tracker = func(string, string, string) (tracker.PullRequestVisitor, error) { return probe, nil }
	if _, err := Scan(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if probe.prCalls != 0 || probe.stateCalls != 1 {
		t.Fatalf("cache initiated PR calls: %+v", probe)
	}
}

func TestInventoryIndexedMissingOrphanRemainsUnknown(t *testing.T) {
	opts := fixture(t)
	opts.UseRoot = filepath.Join(t.TempDir(), "control")
	m, err := storageuse.Open(opts.UseRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	path := filepath.Join(opts.CacheRoot, "agent-build", "orphan", "go")
	resource := storageuse.Resource{Repository: "gone/repository", Class: "agent-build", Identity: "cache:" + path, Location: path}
	use, err := m.AcquireUse(context.Background(), resource)
	if err != nil {
		t.Fatal(err)
	}
	if err = use.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	out, err := Scan(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Resources) != 1 {
		t.Fatalf("registration lost: %+v", out)
	}
	r := out.Resources[0]
	if r.Path != path || r.Repository != "" || r.Eligibility != "unknown" || r.Active != nil || r.LogicalBytes != nil {
		t.Fatal(r)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("created missing cache")
	}
}

type inventoryRemoteFixture struct {
	sha                 string
	stateCalls, prCalls int
}

func (f *inventoryRemoteFixture) VisitStateRefs(ctx context.Context, b tracker.InventoryBudget, visit func(int, string) error) error {
	f.stateCalls++
	return visit(9, f.sha)
}
func (f *inventoryRemoteFixture) VisitPullRequests(ctx context.Context, b tracker.InventoryBudget, visit func(*tracker.PullRequest) error) error {
	f.prCalls++
	return visit(&tracker.PullRequest{Number: 17, State: "open"})
}
func TestInventoryRemotePinnedStateWithoutFetch(t *testing.T) {
	opts := fixture(t)
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	put(t, filepath.Join(root, "state.json"), `{"lease":{"version":1,"issue_number":9,"status":"active","claim_id":"private-claim"},"pr_number":17,"branch":"swarm/issue-9-test"}`)
	git("add", "state.json")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "state")
	sha := git("rev-parse", "HEAD")
	put(t, filepath.Join(root, ".swarm", "worktrees", "issue-9", "data"), "unregistered")
	opts.Repository = ""
	opts.SelectedRoot = root
	opts.Backend = "github"
	storageFixtureTracker(t, opts.SelectedRoot, "github")
	remote := &inventoryRemoteFixture{sha: sha}
	opts.Tracker = func(string, string, string) (tracker.PullRequestVisitor, error) { return remote, nil }
	before := git("show-ref")
	index, _ := os.ReadFile(filepath.Join(root, ".git", "index"))
	out, err := Scan(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if remote.prCalls != 1 || remote.stateCalls != 1 {
		t.Fatal(remote)
	}
	found := false
	for _, r := range out.Resources {
		if r.Class == "pr-worktree" {
			found = true
			if r.Eligibility != "blocked" || r.Active == nil || !*r.Active {
				t.Fatal(r)
			}
		}
		if strings.Contains(fmt.Sprint(r), "private-claim") {
			t.Fatal("claim leaked")
		}
	}
	if !found {
		t.Fatal("missing remote-linked registration")
	}
	if git("show-ref") != before {
		t.Fatal("changed refs")
	}
	after, _ := os.ReadFile(filepath.Join(root, ".git", "index"))
	if string(index) != string(after) {
		t.Fatal("changed index")
	}
}

func TestInventoryCleanMergedWorktreeAndDirtyRetention(t *testing.T) {
	opts := fixture(t)
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	put(t, filepath.Join(root, "file"), "committed\n")
	git("add", "file")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "base")
	sha := git("rev-parse", "HEAD")
	branch := "swarm/issue-1-fixture"
	git("branch", branch)
	path := filepath.Join(root, ".swarm", "worktrees", "issue-1")
	git("worktree", "add", "-q", path, branch)
	put(t, filepath.Join(root, ".swarm", "coordination", "issue-1.json"), fmt.Sprintf(`{"lease":{"version":1,"issue_number":1,"status":"completed"},"branch":%q,"submitted_head_sha":%q,"pr_number":3}`, branch, sha))
	put(t, filepath.Join(root, ".swarm", "local-tracker", "state.json"), fmt.Sprintf(`{"pull_requests":{"3":{"number":3,"state":"closed","head":%q,"base":"main","head_sha":%q,"merged":true,"merged_at":"2026-01-01T00:00:00Z","merge_commit_sha":%q}}}`, branch, sha, sha))
	opts.SelectedRoot = root
	opts.Repository = ""
	opts.Backend = "local"
	storageFixtureTracker(t, opts.SelectedRoot, "local")
	opts.Tracker = func(string, string, string) (tracker.PullRequestVisitor, error) {
		return tracker.NewLocalTracker(root), nil
	}
	find := func() Resource {
		t.Helper()
		out, err := Scan(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range out.Resources {
			if r.Path == path {
				return r
			}
		}
		t.Fatal("missing worktree")
		return Resource{}
	}
	if r := find(); r.Eligibility != "eligible" || r.Active == nil || *r.Active {
		t.Fatalf("clean worktree: %+v", r)
	}
	put(t, opts.RegistryPath, fmt.Sprintf("version: 1\nrepos:\n  local/registered:\n    repo: local/registered\n    path: %s\n    backend: local\n", root))
	opts.Backend = ""
	opts.SelectedRoot = path
	if r := find(); r.Eligibility != "eligible" || r.Repository != "local/registered" {
		t.Fatalf("linked-checkout selection lost main inventory: %+v", r)
	}
	opts.SelectedRoot = root
	put(t, filepath.Join(path, "file"), "changed\n")
	if r := find(); r.Eligibility != "blocked" || !strings.Contains(r.Reason, "differs") {
		t.Fatalf("dirty worktree: %+v", r)
	}
}

// Provider construction and repository-ledger discovery are distinct from a
// PR traversal. Count actual visitor operations rather than construction.
type cacheOnlyRemoteProbe struct{ stateCalls, prCalls int }

func (p *cacheOnlyRemoteProbe) VisitStateRefs(context.Context, tracker.InventoryBudget, func(int, string) error) error {
	p.stateCalls++
	return nil
}
func (p *cacheOnlyRemoteProbe) VisitPullRequests(context.Context, tracker.InventoryBudget, func(*tracker.PullRequest) error) error {
	p.prCalls++
	return nil
}

type retentionFixture func(context.Context, RepositoryScope, func(RetentionEvidence) error) error

func (f retentionFixture) WithRetention(ctx context.Context, s RepositoryScope, visit func(RetentionEvidence) error) error {
	return f(ctx, s, visit)
}
func completeRetention() RetentionSource {
	return retentionFixture(func(_ context.Context, _ RepositoryScope, visit func(RetentionEvidence) error) error {
		return visit(RetentionEvidence{Complete: true, Stable: true})
	})
}

func reclaimFixture(t *testing.T, class string) (ReclaimOptions, *storageuse.Manager, storageuse.Resource) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	storageFixtureTracker(t, repo, "local")
	common := filepath.Join(repo, ".git")
	h := sha256.Sum256([]byte(common))
	key := hex.EncodeToString(h[:16])
	o := ReclaimOptions{Scopes: []RepositoryScope{{repo, common, "local"}}, CacheRoot: filepath.Join(root, "cache"), ScratchRoot: filepath.Join(root, "scratch"), ControlRoot: filepath.Join(root, "control"), Retention: completeRetention()}
	for _, p := range []string{o.CacheRoot, o.ScratchRoot} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	m, err := storageuse.Open(o.ControlRoot, o.CacheRoot, o.ScratchRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	path := filepath.Join(o.CacheRoot, class, key, "go")
	if strings.HasSuffix(class, "scratch") {
		path = filepath.Join(o.ScratchRoot, "swarm-native-fixture")
		if class == "sandbox-scratch" {
			path = filepath.Join(o.ScratchRoot, "swarm-worker-fixture")
		}
	}
	r := storageuse.ResourceFor(key, class, path)
	u, err := m.AcquireUse(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(path, "data"), "reproducible")
	if err := u.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	return o, m, r
}
func TestReclamationPreviewApplyAndRerun(t *testing.T) {
	for _, backend := range []string{"local", "github"} {
		t.Run(backend, func(t *testing.T) {
			o, _, r := reclaimFixture(t, "agent-build")
			o.Scopes[0].Backend = backend
			storageFixtureTracker(t, o.Scopes[0].Root, backend)
			snapshot := reclamationSnapshot(t, filepath.Dir(o.ControlRoot))
			before, _ := os.Stat(o.ControlRoot)
			records, _ := os.ReadDir(o.ControlRoot)
			preview, err := PreviewReclamation(context.Background(), o)
			if err != nil || len(preview.Resources) != 1 || preview.Resources[0].Outcome != ReclaimEligible {
				t.Fatalf("%+v %v", preview, err)
			}
			if !reflect.DeepEqual(snapshot, reclamationSnapshot(t, filepath.Dir(o.ControlRoot))) {
				t.Fatal("preview changed content, metadata or paths")
			}
			after, _ := os.Stat(o.ControlRoot)
			now, _ := os.ReadDir(o.ControlRoot)
			if !before.ModTime().Equal(after.ModTime()) || len(records) != len(now) {
				t.Fatal("preview wrote control storage")
			}
			applied, err := ApplyReclamation(context.Background(), o)
			if err != nil || applied.Resources[0].Outcome != ReclaimRemoved {
				t.Fatalf("%+v %v", applied, err)
			}
			if _, err := os.Stat(r.Location); !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if applied.Resources[0].ObservedLogicalDelta == nil || *applied.Resources[0].ObservedLogicalDelta != 12 {
				t.Fatalf("accounting %+v", applied)
			}
			again, err := ApplyReclamation(context.Background(), o)
			if err != nil || !again.Complete {
				t.Fatalf("rerun %+v %v", again, err)
			}
			for _, item := range again.Resources {
				if item.Outcome != ReclaimRetained || item.Resource.Location == r.Location {
					t.Fatalf("unexpected rerun %+v", again)
				}
			}
			now, _ = os.ReadDir(o.ControlRoot)
			if len(now) != 1 || !strings.HasSuffix(now[0].Name(), ".lock") {
				t.Fatal("registration not pruned or admission lock removed", now)
			}

		})
	}
}
func TestReclamationRetainsUncertainty(t *testing.T) {
	for _, scenario := range []string{"missing", "error", "incomplete", "unstable", "unfinished", "pending", "changed", "symlink", "unknown-ecosystem", "parent", "outside-scope"} {
		t.Run(scenario, func(t *testing.T) {
			class := "agent-build"
			if scenario == "unfinished" {
				class = "native-scratch"
			}
			o, m, r := reclaimFixture(t, class)
			if _, err := PreviewReclamation(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "missing":
				o.Retention = nil
			case "error":
				o.Retention = retentionFixture(func(context.Context, RepositoryScope, func(RetentionEvidence) error) error {
					return errors.New("authority unavailable")
				})
			case "incomplete", "unstable", "unfinished":
				o.Retention = retentionFixture(func(_ context.Context, _ RepositoryScope, v func(RetentionEvidence) error) error {
					return v(RetentionEvidence{Complete: scenario != "incomplete", Stable: scenario != "unstable", Unfinished: scenario == "unfinished"})
				})
			case "pending":
				if _, err := m.AcquireUse(context.Background(), r); err != nil {
					t.Fatal(err)
				}
			case "changed":
				o.Retention = retentionFixture(func(_ context.Context, _ RepositoryScope, v func(RetentionEvidence) error) error {
					if err := os.Rename(r.Location, r.Location+"-old"); err != nil {
						t.Fatal(err)
					}
					put(t, filepath.Join(r.Location, "replacement"), "keep")
					return v(RetentionEvidence{Complete: true, Stable: true})
				})
			case "symlink":
				if err := os.Symlink(t.TempDir(), filepath.Join(r.Location, "link")); err != nil {
					t.Fatal(err)
				}
			case "unknown-ecosystem", "parent":
				newPath := filepath.Join(filepath.Dir(r.Location), "unknown")
				if scenario == "parent" {
					newPath = filepath.Dir(r.Location)
				}
				rr := storageuse.ResourceFor(r.Repository, r.Class, newPath)
				if _, err := m.AcquireUse(context.Background(), rr); err != nil {
					t.Fatal(err)
				}
				// Keep original pending as well so neither registration can be removed.
				if _, err := m.AcquireUse(context.Background(), r); err != nil {
					t.Fatal(err)
				}
			case "outside-scope":
				o.Scopes[0].CommonDirectory = filepath.Join(t.TempDir(), "missing")
			}
			report, _ := ApplyReclamation(context.Background(), o)
			for _, result := range report.Resources {
				if result.Outcome == ReclaimRemoved {
					t.Fatalf("unsafe removal %+v", report)
				}
			}
			if _, err := os.Stat(r.Location); err != nil {
				t.Fatal("resource lost", err)
			}
		})
	}
}
func TestReclamationExplicitScopesAndCancellation(t *testing.T) {
	o, _, r := reclaimFixture(t, "agent-build")
	for _, scopes := range [][]RepositoryScope{nil, {{Root: "relative", CommonDirectory: o.Scopes[0].CommonDirectory, Backend: "local"}}, {o.Scopes[0], {Root: o.Scopes[0].Root, CommonDirectory: o.Scopes[0].CommonDirectory, Backend: "github"}}} {
		bad := o
		bad.Scopes = scopes
		if _, err := ApplyReclamation(context.Background(), bad); err == nil {
			t.Fatal("accepted invalid scope")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if report, err := ApplyReclamation(ctx, o); !errors.Is(err, context.Canceled) || report.Complete {
		t.Fatalf("%+v %v", report, err)
	}
	if _, err := os.Stat(r.Location); err != nil {
		t.Fatal(err)
	}
}
func TestReclamationHoldsExclusionThroughRetention(t *testing.T) {
	o, m, r := reclaimFixture(t, "agent-build")
	o.Retention = retentionFixture(func(ctx context.Context, _ RepositoryScope, v func(RetentionEvidence) error) error {
		waiting, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if _, err := m.AcquireUse(waiting, r); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("admission during retention: %v", err)
		}
		err := v(RetentionEvidence{Complete: true, Stable: true})
		if _, statErr := os.Stat(r.Location); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal("callback released before removal")
		}
		return err
	})
	if report, err := ApplyReclamation(context.Background(), o); err != nil || report.Resources[0].Outcome != ReclaimRemoved {
		t.Fatalf("%+v %v", report, err)
	}
	u, err := m.AcquireUse(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if err = u.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func addReclaimResource(t *testing.T, o ReclaimOptions, m *storageuse.Manager, repo, class string) storageuse.Resource {
	t.Helper()
	common := filepath.Join(repo, ".git")
	h := sha256.Sum256([]byte(common))
	key := hex.EncodeToString(h[:16])
	r := storageuse.ResourceFor(key, class, filepath.Join(o.CacheRoot, class, key, "go"))
	u, err := m.AcquireUse(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(r.Location, "data"), "reproducible")
	if err = u.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}
func TestReclamationMultipleRepositoriesHardlinksAndScopes(t *testing.T) {
	o, m, first := reclaimFixture(t, "agent-build")
	repo := filepath.Join(t.TempDir(), "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	second := addReclaimResource(t, o, m, repo, "validate-deps")
	// Register a second repository but initially exclude it from authority.
	report, err := ApplyReclamation(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(second.Location); err != nil {
		t.Fatal("outside scope removed", err)
	}
	if _, err := os.Stat(first.Location); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first %+v %v", report, err)
	}
	// Recreate first through admission, then share an inode across repositories
	// and an unmanaged external name. The report claims namespace observations.
	u, err := m.AcquireUse(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(first.Location, "data"), "reproducible")
	if err = u.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(second.Location, "data")); err != nil {
		t.Fatal(err)
	}
	if err = os.Link(filepath.Join(first.Location, "data"), filepath.Join(second.Location, "data")); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "outside")
	if err = os.Link(filepath.Join(first.Location, "data"), external); err != nil {
		t.Fatal(err)
	}
	o.Scopes = append(o.Scopes, RepositoryScope{repo, filepath.Join(repo, ".git"), "github"})
	preview, err := PreviewReclamation(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	var localAllocated int64
	for _, r := range preview.Resources {
		if r.Before.AllocatedBytes != nil {
			localAllocated += *r.Before.AllocatedBytes
		}
	}
	if preview.Before.AllocatedBytes == nil || *preview.Before.AllocatedBytes >= localAllocated {
		t.Fatalf("shared inode counted twice: %+v local %d", preview, localAllocated)
	}
	o.Scopes[0], o.Scopes[1] = o.Scopes[1], o.Scopes[0]
	o.Scopes = append(o.Scopes, o.Scopes[0]) // canonical duplicate scope is deduplicated
	applied, err := ApplyReclamation(context.Background(), o)
	if err != nil {
		t.Fatalf("%+v %v", applied, err)
	}
	data, err := os.ReadFile(external)
	if err != nil || string(data) != "reproducible" {
		t.Fatal("external hardlink changed", err)
	}
	for _, r := range applied.Resources {
		if r.Outcome != ReclaimRemoved {
			t.Fatalf("%+v", applied)
		}
	}
}
func TestReclamationCancellationAfterRemovalAndIncompleteDiscovery(t *testing.T) {
	t.Run("cancellation", func(t *testing.T) {
		o, m, first := reclaimFixture(t, "agent-build")
		second := addReclaimResource(t, o, m, o.Scopes[0].Root, "validate-build")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		o.Retention = retentionFixture(func(_ context.Context, _ RepositoryScope, v func(RetentionEvidence) error) error {
			calls++
			err := v(RetentionEvidence{Complete: true, Stable: true})
			cancel()
			return err
		})
		report, err := ApplyReclamation(ctx, o)
		if !errors.Is(err, context.Canceled) || report.Complete || calls != 1 {
			t.Fatalf("%+v %v calls=%d", report, err, calls)
		}
		if _, err := os.Stat(first.Location); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("first removal missing", err)
		}
		if _, err := os.Stat(second.Location); err != nil {
			t.Fatal("scheduled after cancellation", err)
		}
		// Evidence and lock files remain usable on rerun.
		o.Retention = completeRetention()
		if _, err := ApplyReclamation(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("bounded", func(t *testing.T) {
		o, _, r := reclaimFixture(t, "agent-build")
		o.Limits = DefaultLimits()
		o.Limits.Entries = 1
		report, err := ApplyReclamation(context.Background(), o)
		if err == nil || report.Complete {
			t.Fatalf("%+v %v", report, err)
		}
		if _, err := os.Stat(r.Location); err != nil {
			t.Fatal("incomplete discovery authorized removal", err)
		}
	})
}

// Snapshot all fixture roots, including Git/workflow files and durable records.
func reclamationSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		data := []byte(nil)
		if info.Mode().IsRegular() {
			data, err = os.ReadFile(path)
			if err != nil {
				return err
			}
		}
		out[path] = fmt.Sprintf("%v %d %d %x", info.Mode(), info.Size(), info.ModTime().UnixNano(), data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReclamationLinkedWorktreeScopes(t *testing.T) {
	o, _, _ := reclaimFixture(t, "agent-build")
	repo := o.Scopes[0].Root
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
	}
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "--allow-empty", "-qm", "base")
	linked := filepath.Join(filepath.Dir(repo), "linked")
	git("worktree", "add", "-qb", "linked", linked)
	o.Scopes = append(o.Scopes, RepositoryScope{Root: linked, CommonDirectory: o.Scopes[0].CommonDirectory, Backend: "local"})
	snapshot := reclamationSnapshot(t, linked)
	report, err := ApplyReclamation(context.Background(), o)
	if err != nil || len(report.Resources) != 1 || report.Resources[0].Outcome != ReclaimRemoved {
		t.Fatalf("%+v %v", report, err)
	}
	if !reflect.DeepEqual(snapshot, reclamationSnapshot(t, linked)) {
		t.Fatal("linked worktree changed")
	}
}

func TestReclamationInjectedFailures(t *testing.T) {
	for _, phase := range []string{"remove", "after-stat"} {
		t.Run(phase, func(t *testing.T) {
			o, m, first := reclaimFixture(t, "agent-build")
			second := addReclaimResource(t, o, m, o.Scopes[0].Root, "validate-build")
			injected := errors.New("injected " + phase)
			ops := reclamationIO{
				afterStat: func(p *safefs.Root, name string) (os.FileInfo, error) { return p.Lstat(name) },
			}
			calls := 0
			// Candidate order is agent-build before validate-build.
			ops.remove = func(p *safefs.Root, ctx context.Context, name string, info os.FileInfo, visit func() error) error {
				calls++
				if phase == "remove" && calls == 1 {
					return injected
				}
				return p.RemoveAllCheckedContext(ctx, name, info, visit)
			}
			stats := 0
			ops.afterStat = func(p *safefs.Root, name string) (os.FileInfo, error) {
				stats++
				waiting, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
				defer cancel()
				resource := first
				if stats == 2 {
					resource = second
				}
				if _, err := m.AcquireUse(waiting, resource); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("admission during after observation: %v", err)
				}
				if phase == "after-stat" && stats == 1 {
					return nil, injected
				}
				return p.Lstat(name)
			}
			report, err := reclaimWithIO(context.Background(), o, true, ops)
			if !errors.Is(err, injected) || report.Complete || report.Resources[0].Outcome != ReclaimPartial {
				t.Fatalf("%+v %v", report, err)
			}
			if _, err := os.Stat(second.Location); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("independent resource not removed", err)
			}
			if phase == "after-stat" && report.Resources[0].ObservedLogicalDelta != nil {
				t.Fatal("failed after-stat claimed savings")
			}
			u, err := m.AcquireUse(context.Background(), first)
			if err != nil {
				t.Fatal("exclusion leaked", err)
			}
			if err = u.Finish(context.Background()); err != nil {
				t.Fatal(err)
			}
			again, err := ApplyReclamation(context.Background(), o)
			if err != nil {
				t.Fatalf("rerun %+v %v", again, err)
			}
		})
	}
}

type backendPRFixture struct {
	pr    *tracker.PullRequest
	visit func()
	sha   func() string
}

func (f backendPRFixture) UpstreamRepo() string { return "fixture/repo" }

func (f backendPRFixture) VisitStateRefs(_ context.Context, _ tracker.InventoryBudget, v func(int, string) error) error {
	if f.sha == nil {
		return errors.New("state refs unavailable")
	}
	return v(1, f.sha())
}
func (f backendPRFixture) VisitPullRequests(_ context.Context, _ tracker.InventoryBudget, v func(*tracker.PullRequest) error) error {
	if f.visit != nil {
		f.visit()
	}
	return v(f.pr)
}

// backendReclaimFixture uses actual local authority or a bare Git remote. Only
// GitHub's PR API is replaced; state enumeration and object fetches run Git.
func backendReclaimFixture(t *testing.T, backend, class string) (ReclaimOptions, *storageuse.Manager, storageuse.Resource, func(string), string) {
	t.Helper()
	return backendReclaimLayoutFixture(t, backend, class, coordination.BranchLayout)
}

func backendReclaimLayoutFixture(t *testing.T, backend, class string, layout coordination.RefLayout) (ReclaimOptions, *storageuse.Manager, storageuse.Resource, func(string), string) {
	t.Helper()
	o, m, r := reclaimFixture(t, class)
	repo := o.Scopes[0].Root
	o.Scopes[0].Backend = backend
	storageFixtureTracker(t, o.Scopes[0].Root, backend)
	state := func(status string) string {
		return fmt.Sprintf(`{"lease":{"version":1,"issue_number":1,"status":%q},"branch":"swarm/issue-1-test","submitted_head_sha":"abc","pr_number":2}`, status)
	}
	now := time.Now()
	pr := &tracker.PullRequest{Number: 2, State: "closed", Merged: true, MergedAt: &now, MergeCommitSHA: "def", HeadSHA: "abc", Head: "swarm/issue-1-test", HeadRepo: "fixture/repo", BaseRepo: "fixture/repo"}
	update := func(status string) {
		put(t, filepath.Join(repo, ".swarm", "coordination", "issue-1.json"), state(status))
	}
	remote := ""
	pinned := ""
	if backend == "github" {
		seed := t.TempDir()
		remote = filepath.Join(t.TempDir(), "remote.git")
		git := func(root string, args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = root
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %s %v", args, out, err)
			}
			return strings.TrimSpace(string(out))
		}
		git(seed, "init", "-q", "--initial-branch=main")
		git(seed, "init", "--bare", "-q", "--initial-branch=main", remote)
		git(seed, "remote", "add", "origin", remote)
		git(repo, "remote", "add", "origin", remote)
		if layout == coordination.HiddenLayout {
			put(t, filepath.Join(seed, ".swarm", "config.yaml"), retentionNamespaceConfig("hidden"))
			git(seed, "add", ".swarm/config.yaml")
		}
		git(seed, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "--allow-empty", "-qm", "trusted default")
		git(seed, "push", "-q", "origin", "HEAD:refs/heads/main")
		git(seed, "checkout", "--orphan", "ledger")
		git(seed, "rm", "-rf", "--ignore-unmatch", ".")
		update = func(status string) {
			put(t, filepath.Join(seed, "state.json"), state(status))
			git(seed, "add", "state.json")
			git(seed, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", status)
			git(seed, "push", "-q", "origin", "HEAD:"+layout.StateRef(1))
			pinned = git(seed, "rev-parse", "HEAD")
		}
	}
	update("completed")
	o.Retention = BackendRetention{Apply: true, Tracker: func(RepositoryScope) (tracker.PullRequestVisitor, error) {
		return backendPRFixture{pr: pr, sha: func() string { return pinned }}, nil
	}}
	return o, m, r, update, remote
}
func TestReclamationBackendSnapshotsAndEligibleRemoval(t *testing.T) {
	for _, backend := range []string{"local", "github"} {
		for _, class := range []string{"agent-build", "validate-build", "agent-deps", "validate-deps", "native-scratch", "sandbox-scratch"} {
			t.Run(backend+"/"+class, func(t *testing.T) {
				o, _, r, _, _ := backendReclaimFixture(t, backend, class)
				source := o.Retention.(BackendRetention)
				source.Apply = false
				o.Retention = source
				preview, err := PreviewReclamation(context.Background(), o)
				if err != nil {
					t.Fatal(err)
				}
				want := ReclaimEligible
				if backend == "github" {
					want = ReclaimRetained
				}
				if len(preview.Resources) != 1 || preview.Resources[0].Outcome != want {
					t.Fatalf("preview %+v", preview)
				}
				if _, err = os.Stat(r.Location); err != nil {
					t.Fatal(err)
				}
				source.Apply = true
				o.Retention = source
				applied, err := ApplyReclamation(context.Background(), o)
				if err != nil || applied.Resources[0].Outcome != ReclaimRemoved {
					t.Fatalf("apply %+v %v", applied, err)
				}
				again, err := ApplyReclamation(context.Background(), o)
				if err != nil || !again.Complete {
					t.Fatalf("rerun %+v %v", again, err)
				}
				for _, item := range again.Resources {
					if item.Resource.Location == r.Location || item.Outcome != ReclaimRetained {
						t.Fatalf("unexpected rerun %+v", again)
					}
				}

			})
		}
	}
}
func TestReclamationBackendFreshnessAndFetchFailure(t *testing.T) {
	for _, backend := range []string{"local", "github"} {
		for _, scenario := range []string{"advance", "unreadable", "active-use", "maintenance-wins"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				o, m, r, update, remote := backendReclaimFixture(t, backend, "native-scratch")
				// Establish pinned preview objects, then change authority before apply.
				b := Budget{Limits: DefaultLimits()}
				if _, err := ReadRetentionSnapshot(context.Background(), o.Scopes[0], "", true, &b); err != nil {
					t.Fatal(err)
				}
				src := o.Retention.(BackendRetention)
				src.Apply = false
				o.Retention = src
				if _, err := PreviewReclamation(context.Background(), o); err != nil {
					t.Fatal(err)
				}
				src.Apply = true
				o.Retention = src
				switch scenario {
				case "advance":
					update("active")
				case "unreadable":
					if backend == "github" {
						if err := os.Rename(remote, remote+"-gone"); err != nil {
							t.Fatal(err)
						}
					} else {
						put(t, filepath.Join(o.Scopes[0].Root, ".swarm", "coordination", "issue-1.json"), "invalid")
					}
				case "active-use":
					u, err := m.AcquireUse(context.Background(), r)
					if err != nil {
						t.Fatal(err)
					}
					defer u.Finish(context.Background())
				case "maintenance-wins":
					// A contender attempts admission while the real backend source visits.
					// Cancellation provides a deterministic barrier without timing sleeps.
					original := src.Tracker
					src.Tracker = func(scope RepositoryScope) (tracker.PullRequestVisitor, error) {
						tr, err := original(scope)
						if err != nil {
							return nil, err
						}
						f := tr.(backendPRFixture)
						f.visit = func() {
							ctx, cancel := context.WithCancel(context.Background())
							started := make(chan struct{})
							done := make(chan error, 1)
							go func() {
								close(started)
								u, e := m.AcquireUse(ctx, r)
								if u != nil {
									u.Finish(context.Background())
								}
								done <- e
							}()
							<-started
							cancel()
							if e := <-done; !errors.Is(e, context.Canceled) {
								t.Errorf("admission crossed maintenance: %v", e)
							}
						}
						return f, nil
					}
					o.Retention = src
				}
				out, err := ApplyReclamation(context.Background(), o)
				if err != nil {
					t.Fatal(err)
				}
				want := ReclaimRetained
				if scenario == "maintenance-wins" {
					want = ReclaimRemoved
				}
				if len(out.Resources) != 1 || out.Resources[0].Outcome != want {
					t.Fatalf("%+v", out)
				}
				if want == ReclaimRetained {
					if _, err := os.Stat(r.Location); err != nil {
						t.Fatal("resource lost", err)
					}
				}
			})
		}
	}
}

func TestReclamationMissingRootsRemainNonCreating(t *testing.T) {
	o, _, r := reclaimFixture(t, "native-scratch")
	o.ControlRoot = filepath.Join(t.TempDir(), "missing-control")
	o.CacheRoot = filepath.Join(t.TempDir(), "missing-cache")
	o.Retention = nil
	for _, apply := range []bool{false, true} {
		var report ReclamationReport
		var err error
		if apply {
			report, err = ApplyReclamation(context.Background(), o)
		} else {
			report, err = PreviewReclamation(context.Background(), o)
		}
		if err != nil || len(report.Resources) != 1 || report.Resources[0].Outcome != ReclaimRetained {
			t.Fatalf("%+v %v", report, err)
		}
		for _, p := range []string{o.CacheRoot, o.ControlRoot} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatal("created missing root", p, err)
			}
		}
		if _, err := os.Stat(r.Location); err != nil {
			t.Fatal("unregistered scratch removed", err)
		}
	}
}

func TestReclamationBackendMultipleRepositories(t *testing.T) {
	for _, backend := range []string{"local", "github"} {
		t.Run(backend, func(t *testing.T) {
			o, m, first, _, _ := backendReclaimFixture(t, backend, "agent-build")
			other, _, outside, _, _ := backendReclaimFixture(t, backend, "validate-build")
			o.Scopes = append(o.Scopes, other.Scopes[0])
			second := addReclaimResource(t, o, m, other.Scopes[0].Root, "validate-deps")
			expected := map[string]bool{first.Location: true, second.Location: true}
			for _, scope := range o.Scopes {
				for _, class := range []string{"agent-build", "validate-build", "agent-deps", "validate-deps"} {
					item := addReclaimResource(t, o, m, scope.Root, class)
					expected[item.Location] = true
				}
				hash := sha256.Sum256([]byte(scope.CommonDirectory))
				key := hex.EncodeToString(hash[:16])
				for _, kind := range []struct{ class, prefix string }{{"native-scratch", "swarm-native-"}, {"sandbox-scratch", "swarm-worker-"}} {
					path := filepath.Join(o.ScratchRoot, kind.prefix+key)
					item := storageuse.ResourceFor(key, kind.class, path)
					use, err := m.AcquireUse(context.Background(), item)
					if err != nil {
						t.Fatal(err)
					}
					put(t, filepath.Join(path, "data"), "scratch")
					if err := use.Finish(context.Background()); err != nil {
						t.Fatal(err)
					}
					expected[path] = true
				}
			}
			outsideLink := filepath.Join(t.TempDir(), "external-hardlink")
			if err := os.Link(filepath.Join(first.Location, "data"), outsideLink); err != nil {
				t.Fatal(err)
			}
			source := o.Retention.(BackendRetention)
			source.Budget = &Budget{Limits: DefaultLimits()}
			o.Retention = source
			put(t, filepath.Join(o.CacheRoot, "go-build", "legacy", "data"), "keep legacy")
			report, err := ApplyReclamation(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			outcomes := map[string]ReclamationOutcome{}
			for _, item := range report.Resources {
				outcomes[item.Resource.Location] = item.Outcome
			}
			for path := range expected {
				if outcomes[path] != ReclaimRemoved {
					t.Fatalf("eligible leaf %s not removed: %+v", path, report)
				}
			}
			if raw, err := os.ReadFile(outsideLink); err != nil || string(raw) != "reproducible" {
				t.Fatal("external hardlink lost", err)
			}
			if _, err := os.Stat(outside.Location); err != nil {
				t.Fatal("cross-root deletion", err)
			}
			if _, err := os.Stat(filepath.Join(o.CacheRoot, "go-build", "legacy", "data")); err != nil {
				t.Fatal("legacy deletion", err)
			}
		})
	}
}
func TestReclamationBackendCacheUseWins(t *testing.T) {
	for _, backend := range []string{"local", "github"} {
		t.Run(backend, func(t *testing.T) {
			o, m, r, _, _ := backendReclaimFixture(t, backend, "agent-build")
			use, err := m.AcquireUse(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			report, err := ApplyReclamation(context.Background(), o)
			if err != nil || report.Resources[0].Outcome != ReclaimRetained {
				t.Fatalf("%+v %v", report, err)
			}
			if _, err := os.Stat(r.Location); err != nil {
				t.Fatal(err)
			}
			if err := use.Finish(context.Background()); err != nil {
				t.Fatal(err)
			}
			report, err = ApplyReclamation(context.Background(), o)
			if err != nil || report.Resources[0].Outcome != ReclaimRemoved {
				t.Fatalf("idle %+v %v", report, err)
			}
		})
	}
}

// The fixture writes each ledger through a file, never one dataset-sized buffer.
func inventoryScaleObjects(t *testing.T, root string, count int, size func(int) int64) (map[int]string, []*tracker.PullRequest, int64, int64) {
	t.Helper()
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	refs := map[int]string{}
	prs := []*tracker.PullRequest{}
	var total, largest int64
	chunk := strings.Repeat("x", 8192)
	for n := 1; n <= count; n++ {
		path := filepath.Join(t.TempDir(), "state.json")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		prefix := fmt.Sprintf(`{"lease":{"version":1,"issue_number":%d,"status":"completed","phase":"submitted"},"branch":"swarm/issue-%d-test","submitted_head_sha":"abc","pr_number":%d,"pr_url":"https://example.test/pr/%d","artifacts":[{"body":"`, n, n, 1000+n, 1000+n)
		suffix := `"}],"last_rebase":{"plans":[{"body":"` + strings.Repeat("p", 6474) + `"}],"artifacts":[{"body":"` + strings.Repeat("a", 11543) + `"}]},"role_runs":[{"history":[true,null,{"ignored":"escaped\nvalue"}]}]}`
		want := size(n)
		padding := want - int64(len(prefix)+len(suffix))
		if padding < 0 {
			t.Fatal("invalid fixture size")
		}
		if _, err = io.WriteString(f, prefix); err != nil {
			t.Fatal(err)
		}
		for padding > 0 {
			part := int64(len(chunk))
			if padding < part {
				part = padding
			}
			if _, err = io.WriteString(f, chunk[:part]); err != nil {
				t.Fatal(err)
			}
			padding -= part
		}
		if _, err = io.WriteString(f, suffix); err != nil {
			t.Fatal(err)
		}
		if err = f.Close(); err != nil {
			t.Fatal(err)
		}
		blob := git("", "hash-object", "-w", path)
		tree := git("100644 blob "+blob+"\tstate.json\n", "mktree")
		sha := git("", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit-tree", tree, "-m", "inventory")
		git("", "update-ref", fmt.Sprintf("refs/heads/swarm-state/issue-%d", n), sha)
		refs[n] = sha
		total += want
		if want > largest {
			largest = want
		}
		now := time.Now()
		prs = append(prs, &tracker.PullRequest{Number: 1000 + n, HTMLURL: fmt.Sprintf("https://example.test/pr/%d", 1000+n), State: "closed", Merged: true, MergedAt: &now, MergeCommitSHA: "def", HeadSHA: "abc", Head: fmt.Sprintf("swarm/issue-%d-test", n), HeadRepo: "fixture/repo", BaseRepo: "fixture/repo"})
	}
	return refs, prs, total, largest
}

type inventoryScaleVisitor struct {
	refs map[int]string
	prs  []*tracker.PullRequest
}

func (v inventoryScaleVisitor) UpstreamRepo() string { return "fixture/repo" }
func (v inventoryScaleVisitor) VisitStateRefs(ctx context.Context, b tracker.InventoryBudget, visit func(int, string) error) error {
	for n, sha := range v.refs {
		if err := visit(n, sha); err != nil {
			return err
		}
	}
	return nil
}
func (v inventoryScaleVisitor) VisitPullRequests(ctx context.Context, b tracker.InventoryBudget, visit func(*tracker.PullRequest) error) error {
	for _, pr := range v.prs {
		if err := visit(pr); err != nil {
			return err
		}
	}
	return nil
}

func TestReclamationInventoryRealLedgerScale(t *testing.T) {
	o, manager, resource := reclaimFixture(t, "agent-build")
	// Real control roots hold registrations for many independent producer leaves.
	for n := 1; n < 3500; n++ {
		r := storageuse.ResourceFor(resource.Repository, "native-scratch", filepath.Join(o.ScratchRoot, fmt.Sprintf("swarm-native-scale-%d", n)))
		u, err := manager.AcquireUse(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		if err := u.Finish(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	o.Scopes[0].Backend = "github"
	storageFixtureTracker(t, o.Scopes[0].Root, "github")
	var baseline int64
	var finalRefs map[int]string
	var finalPRs []*tracker.PullRequest
	for _, extra := range []int64{0, 10000} {
		refs, prs, total, largest := inventoryScaleObjects(t, o.Scopes[0].Root, 445, func(n int) int64 {
			if n == 1 {
				return 4533441 + extra
			}
			if n == 445 {
				return 240566 + extra
			}
			return 240398 + extra
		})
		if extra == 0 && (total < 110000000 || total > 115000000 || largest < 4533441) {
			t.Fatal(total, largest)
		}
		finalRefs, finalPRs = refs, prs
		apiTracker := scaleAPITracker(t, refs, prs)
		beforeRefs := prunedInventoryRefs(t, o.Scopes[0].Root)
		b := &Budget{Limits: DefaultLimits()}
		source := BackendRetention{Budget: b, Tracker: func(RepositoryScope) (tracker.PullRequestVisitor, error) {
			return apiTracker, nil
		}}
		if _, err := ReadRetentionSnapshot(context.Background(), o.Scopes[0], "", false, b, inventoryScaleVisitor{refs, prs}); err != nil {
			t.Fatal(err)
		}
		o.Retention = source
		report, err := PreviewReclamation(context.Background(), o)
		if err != nil || !report.Complete || len(report.Resources) != 1 || report.Resources[0].Outcome != ReclaimEligible {
			t.Fatalf("%+v %v", report, err)
		}
		if b.Counters.Bytes >= DefaultLimits().Bytes {
			t.Fatal(b.Counters)
		}
		if extra == 0 {
			baseline = b.Counters.Bytes
		} else if baseline != b.Counters.Bytes {
			t.Fatalf("input-scaled charge %d %d", baseline, b.Counters.Bytes)
		}
		if _, err = os.Stat(resource.Location); err != nil {
			t.Fatal(err)
		}
		if beforeRefs != prunedInventoryRefs(t, o.Scopes[0].Root) {
			t.Fatal("preview mutated state refs")
		}
		if _, err := os.Stat(filepath.Join(o.Scopes[0].Root, ".git", "FETCH_HEAD")); !os.IsNotExist(err) {
			t.Fatal("preview fetched", err)
		}
		t.Logf("refs=%d total=%d largest=%d budget=%d", len(refs), total, largest, b.Counters.Bytes)
	}
	// Apply fetches freshly from the fixture's real local remote while holding
	// exact-resource maintenance exclusion; no network or credentials are used.
	if out, err := exec.Command("git", "-C", o.Scopes[0].Root, "remote", "add", "origin", o.Scopes[0].Root).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	seedInventoryTrustedDefault(t, o.Scopes[0].Root)
	apiTracker := scaleAPITracker(t, finalRefs, finalPRs)
	o.Retention = BackendRetention{Apply: true, Tracker: func(RepositoryScope) (tracker.PullRequestVisitor, error) { return apiTracker, nil }}
	pending := storageuse.ResourceFor(resource.Repository, "native-scratch", filepath.Join(o.ScratchRoot, "swarm-native-pending"))
	if _, err := manager.AcquireUse(context.Background(), pending); err != nil {
		t.Fatal(err)
	}
	report, err := ApplyReclamation(context.Background(), o)
	if err != nil || !report.Complete {
		t.Fatalf("apply complete=%v err=%v", report.Complete, err)
	}
	if _, err := os.Stat(resource.Location); !os.IsNotExist(err) {
		t.Fatal("eligible cache retained", err)
	}
	remaining := 0
	if err := storageuse.VisitResources(context.Background(), o.ControlRoot, 1, func() error { return nil }, func(int64) error { return nil }, func(r storageuse.Resource) error {
		remaining++
		if r != pending {
			t.Errorf("unexpected record %v", r)
		}
		return nil
	}, true); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatal("dead registrations not pruned", remaining)
	}
	report, err = ApplyReclamation(context.Background(), o)
	if err != nil || !report.Complete {
		t.Fatalf("second apply %+v %v", report, err)
	}
	for _, item := range report.Resources {
		if item.Outcome != ReclaimRetained {
			t.Fatalf("second apply changed resource %+v", item)
		}
	}
	// A bounded allocation observation catches whole-object buffering separately
	// from retained-memory accounting. Dataset setup is outside measurement.
	body := strings.NewReader(`{"lease":{"version":1,"issue_number":1},"ignored":"` + strings.Repeat("x", 4533441) + `"}`)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = lease.ProjectInventory(context.Background(), body, func(int64) error { return nil })
	runtime.ReadMemStats(&after)
	if err != nil || after.TotalAlloc-before.TotalAlloc > 1<<20 {
		t.Fatalf("allocation=%d err=%v", after.TotalAlloc-before.TotalAlloc, err)
	}
	t.Logf("parser allocation bytes=%d", after.TotalAlloc-before.TotalAlloc)
}

func TestReclamationInventoryOverLimitRetains(t *testing.T) {
	for _, backend := range []string{"github", "local"} {
		t.Run(backend, func(t *testing.T) {
			o, _, resource := reclaimFixture(t, "agent-build")
			o.Scopes[0].Backend = backend
			storageFixtureTracker(t, o.Scopes[0].Root, backend)
			refs, prs, _, _ := inventoryScaleObjects(t, o.Scopes[0].Root, 1, func(int) int64 { return coordination.InventoryInputLimit + 1 })
			if backend == "github" {
				if out, err := exec.Command("git", "-C", o.Scopes[0].Root, "remote", "add", "origin", o.Scopes[0].Root).CombinedOutput(); err != nil {
					t.Fatal(string(out), err)
				}
			}
			if backend == "github" {
				seedInventoryTrustedDefault(t, o.Scopes[0].Root)
			}
			if backend == "local" {
				data, err := exec.Command("git", "-C", o.Scopes[0].Root, "show", refs[1]+":state.json").Output()
				if err != nil {
					t.Fatal(err)
				}
				put(t, filepath.Join(o.Scopes[0].Root, ".swarm", "coordination", "issue-1.json"), string(data))
			}
			for _, missing := range []bool{false, true} {
				if missing {
					if backend == "github" {
						refs[1] = strings.Repeat("a", 40)
					} else {
						put(t, filepath.Join(o.Scopes[0].Root, ".swarm", "coordination", "issue-1.json"), "invalid")
					}
				}
				failures := map[string]error{}
				o.Retention = BackendRetention{Apply: backend == "github" && !missing, Failures: failures, Tracker: func(RepositoryScope) (tracker.PullRequestVisitor, error) {
					return inventoryScaleVisitor{refs, prs}, nil
				}}
				report, err := ApplyReclamation(context.Background(), o)
				if err != nil || report.Complete || len(report.Resources) != 1 || report.Resources[0].Outcome != ReclaimRetained || len(failures) != 1 {
					t.Fatalf("%+v failures=%v err=%v", report, failures, err)
				}
				reason := report.Resources[0].Reason
				if strings.Contains(reason, "signal: killed") || !strings.Contains(reason, "issue 1") {
					t.Fatal(reason)
				}
				if _, err = os.Stat(resource.Location); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func prunedInventoryRefs(t *testing.T, root string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "show-ref").Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// An unavailable issue cannot erase independently pinned issue projections.
func TestReclamationInventoryIssueFailureIsolation(t *testing.T) {
	for _, backend := range []string{"local", "github"} {
		t.Run(backend, func(t *testing.T) {
			o, _, _ := reclaimFixture(t, "agent-build")
			o.Scopes[0].Backend = backend
			storageFixtureTracker(t, o.Scopes[0].Root, backend)
			refs, prs, _, _ := inventoryScaleObjects(t, o.Scopes[0].Root, 2, func(int) int64 { return 40000 })
			if backend == "github" {
				seedInventoryTrustedDefault(t, o.Scopes[0].Root)
			}
			if backend == "local" {
				data, err := exec.Command("git", "-C", o.Scopes[0].Root, "show", refs[1]+":state.json").Output()
				if err != nil {
					t.Fatal(err)
				}
				put(t, filepath.Join(o.Scopes[0].Root, ".swarm", "coordination", "issue-1.json"), string(data))
				put(t, filepath.Join(o.Scopes[0].Root, ".swarm", "coordination", "issue-2.json"), "invalid")
			} else {
				refs[2] = strings.Repeat("a", 40)
			}
			b := &Budget{Limits: DefaultLimits()}
			states, err := ReadRetentionSnapshot(context.Background(), o.Scopes[0], "", false, b, inventoryScaleVisitor{refs, prs})
			if err == nil || !strings.Contains(err.Error(), "issue 2") || len(states[1]) == 0 || states[2] != nil {
				t.Fatalf("states=%v err=%v", states, err)
			}
			if strings.Contains(err.Error(), "interrupted") || strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), "()") {
				t.Fatal(err)
			}
		})
	}
}

type scaleRoundTripper func(*http.Request) (*http.Response, error)

func (f scaleRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Exercise the production bounded API visitors, including realistic ignored PR
// payloads, rather than bypassing their byte and retained-memory accounting.
func scaleAPITracker(t *testing.T, refs map[int]string, prs []*tracker.PullRequest) *tracker.GitHubTracker {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = scaleRoundTripper(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		rows := []map[string]any{}
		switch {
		case strings.Contains(req.URL.Path, "/pulls"):
			page, _ := strconv.Atoi(req.URL.Query().Get("page"))
			start := (page - 1) * 100
			for n := start; n < min(start+100, 500); n++ {
				pr := &tracker.PullRequest{Number: 2000 + n, State: "open"}
				if n < len(prs) {
					pr = prs[n]
				}
				rows = append(rows, map[string]any{"number": pr.Number, "state": pr.State, "merged_at": pr.MergedAt, "merge_commit_sha": pr.MergeCommitSHA, "head": map[string]any{"ref": pr.Head, "sha": pr.HeadSHA, "repo": map[string]string{"full_name": "fixture/repo"}}, "base": map[string]any{"ref": "main", "repo": map[string]string{"full_name": "fixture/repo"}}, "body": strings.Repeat("plan \"step\"\\path\n\t<&>", 3000), "title": "Implement approved plan", "user": map[string]any{"login": "builder", "id": 42}, "labels": []map[string]string{{"name": "swarm:work"}}, "url": "https://api.github.com/repos/fixture/repo/pulls/" + strconv.Itoa(pr.Number)})
			}
		case strings.Contains(req.URL.Path, "heads/swarm-state/"):
			for n, sha := range refs {
				rows = append(rows, map[string]any{"ref": fmt.Sprintf("refs/heads/swarm-state/issue-%d", n), "object": map[string]string{"sha": sha, "type": "commit"}, "url": strings.Repeat("u", 1000)})
			}
		case strings.Contains(req.URL.Path, "swarm/state/"):
		default:
			t.Errorf("unexpected API request %s", req.URL.Path)
		}
		if err := json.NewEncoder(rec).Encode(rows); err != nil {
			return nil, err
		}
		return rec.Result(), nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	t.Setenv("SWARM_GITHUB_TOKEN", "fixture-token")
	t.Setenv("GH_TOKEN", "fixture-token")
	t.Setenv("GH_HOST", "github.com")
	tr, err := tracker.NewGitHubTracker("fixture/repo")
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestReclamationTrackerLimitRetains(t *testing.T) {
	o, _, r := reclaimFixture(t, "agent-build")
	o.Scopes[0].Backend = "github"
	storageFixtureTracker(t, o.Scopes[0].Root, "github")
	refs, prs, _, _ := inventoryScaleObjects(t, o.Scopes[0].Root, 1, func(int) int64 { return 240398 })
	tr := scaleAPITracker(t, refs, prs)
	// Force retained-projection exhaustion without changing input ceilings.
	limits := DefaultLimits()
	limits.Bytes = 4096
	failures := map[string]error{}
	o.Retention = BackendRetention{Budget: &Budget{Limits: limits}, Failures: failures, Tracker: func(RepositoryScope) (tracker.PullRequestVisitor, error) { return tr, nil }}
	report, err := PreviewReclamation(t.Context(), o)
	if err != nil || report.Complete || len(report.Resources) != 1 || report.Resources[0].Outcome != ReclaimRetained || !strings.Contains(report.Resources[0].Reason, "limit") || len(failures) != 1 {
		t.Fatalf("%+v %v failures=%v", report, err, failures)
	}
	if _, err := os.Stat(r.Location); err != nil {
		t.Fatal(err)
	}
}

func TestReclamationDeadRegistrationPruningMakesBoundedProgress(t *testing.T) {
	o, m, r := reclaimFixture(t, "agent-build")
	for n := 0; n < 150; n++ {
		dead := storageuse.ResourceFor(r.Repository, "native-scratch", filepath.Join(o.ScratchRoot, fmt.Sprintf("swarm-native-dead-%d", n)))
		u, err := m.AcquireUse(t.Context(), dead)
		if err != nil {
			t.Fatal(err)
		}
		if err = u.Finish(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	limits := DefaultLimits()
	limits.Records = 1
	limits.Bytes = 512 << 10
	o.Limits = limits
	previous := 151
	for attempt := 0; attempt < 10; attempt++ {
		report, err := ApplyReclamation(t.Context(), o)
		files, e := filepath.Glob(filepath.Join(o.ControlRoot, "*.json"))
		if e != nil {
			t.Fatal(e)
		}
		if len(files) >= previous {
			t.Fatalf("no pruning progress: before=%d after=%d err=%v", previous, len(files), err)
		}
		previous = len(files)
		if err == nil && report.Complete {
			if len(files) != 0 {
				t.Fatal("completed apply left registrations", files)
			}
			if _, e := os.Stat(r.Location); !os.IsNotExist(e) {
				t.Fatal("eligible cache retained", e)
			}
			return
		}
		// Incomplete discovery may prune completed absent metadata, but may not
		// remove the existing cache, even if it was visited before the budget failed.
		if _, e := os.Stat(r.Location); e != nil {
			t.Fatal("cache removed on incomplete discovery", e)
		}
	}
	t.Fatal("bounded reruns never finished")
}

func TestReclamationLargeReadOnlyModuleLeaf(t *testing.T) {
	o, _, r := reclaimFixture(t, "agent-deps")
	module := filepath.Join(r.Location, "pkg", "mod", "example.org", "module@v1.0.0")
	if err := os.MkdirAll(module, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60000; i++ {
		if err := os.WriteFile(filepath.Join(module, fmt.Sprintf("file-%05d.go", i)), nil, 0400); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(module, 0500); err != nil {
		t.Fatal(err)
	}
	// Usage exhaustion is advisory; layout and ownership still authorize cleanup.
	o.Limits = DefaultLimits()
	o.Limits.Entries = 1000
	preview, err := PreviewReclamation(context.Background(), o)
	if err != nil || !preview.Complete || len(preview.Resources) != 1 || preview.Resources[0].Outcome != ReclaimEligible {
		t.Fatalf("preview %+v %v", preview, err)
	}
	applied, err := ApplyReclamation(context.Background(), o)
	if err != nil || len(applied.Resources) != 1 || applied.Resources[0].Outcome != ReclaimRemoved {
		t.Fatalf("apply %+v %v", applied, err)
	}
	if _, err := os.Stat(r.Location); !os.IsNotExist(err) {
		t.Fatalf("leaf remains: %v", err)
	}
}

func TestReclamationRemovalBoundRetains(t *testing.T) {
	o, _, r := reclaimFixture(t, "agent-deps")
	path := r.Location
	for i := 0; i < 66; i++ {
		path = filepath.Join(path, "d")
	}
	put(t, filepath.Join(path, "data"), "keep")
	report, err := ApplyReclamation(context.Background(), o)
	if err == nil || len(report.Resources) != 1 || report.Resources[0].Outcome != ReclaimRetained || !strings.Contains(report.Resources[0].Reason, "traversal limit") {
		t.Fatalf("%+v %v", report, err)
	}
	if data, err := os.ReadFile(filepath.Join(path, "data")); err != nil || string(data) != "keep" {
		t.Fatalf("leaf changed: %s %v", data, err)
	}
}

func TestReclamationIdentityLimitIsAdvisory(t *testing.T) {
	o, m, r := reclaimFixture(t, "agent-build")
	o.Limits = DefaultLimits()
	o.Limits.Identities = 1
	second := storageuse.ResourceFor(r.Repository, "validate-build", filepath.Join(o.CacheRoot, "validate-build", r.Repository, "go"))
	secondUse, err := m.AcquireUse(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(second.Location, "data"), "second finished cache")
	if err := secondUse.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	pending := storageuse.ResourceFor(r.Repository, r.Class, filepath.Join(filepath.Dir(r.Location), "rust"))
	u, err := m.AcquireUse(context.Background(), pending)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { u.Finish(context.Background()) })
	put(t, filepath.Join(pending.Location, "sentinel"), "pending")
	unknown := filepath.Join(filepath.Dir(r.Location), "c-cpp")
	put(t, filepath.Join(unknown, "sentinel"), "unknown")
	preview, err := PreviewReclamation(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range preview.Resources {
		if item.Resource.Location == r.Location || item.Resource.Location == second.Location {
			found = true
			if item.Outcome != ReclaimEligible || item.Before.AllocatedBytes != nil {
				t.Fatalf("%+v", item)
			}
		}
	}
	if !found {
		t.Fatal("finished cache missing")
	}
	applied, err := ApplyReclamation(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range applied.Resources {
		if (item.Resource.Location == r.Location || item.Resource.Location == second.Location) && item.Outcome != ReclaimRemoved {
			t.Fatalf("%+v", item)
		}
	}
	if _, err := os.Stat(r.Location); !os.IsNotExist(err) {
		t.Fatal("finished cache retained", err)
	}
	if _, err := os.Stat(second.Location); !os.IsNotExist(err) {
		t.Fatal("second finished cache retained", err)
	}
	for _, path := range []string{pending.Location, unknown} {
		if _, err := os.Stat(filepath.Join(path, "sentinel")); err != nil {
			t.Fatal("protected sentinel lost", err)
		}
	}
}

func TestReclamationIdentityLimitPendingAfterPreview(t *testing.T) {
	o, m, r := reclaimFixture(t, "agent-build")
	o.Limits = DefaultLimits()
	o.Limits.Identities = 1
	preview, err := PreviewReclamation(context.Background(), o)
	if err != nil || len(preview.Resources) != 1 || preview.Resources[0].Outcome != ReclaimEligible {
		t.Fatal(preview, err)
	}
	u, err := m.AcquireUse(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Finish(context.Background())
	result, err := ApplyReclamation(context.Background(), o)
	if err != nil || len(result.Resources) != 1 || result.Resources[0].Outcome != ReclaimRetained {
		t.Fatal(result, err)
	}
	if _, err := os.Stat(filepath.Join(r.Location, "data")); err != nil {
		t.Fatal(err)
	}
}

// TestRecoveryCoordinatorHelper runs only in a killed subprocess. It admits
// through the real coordinator API and publishes readiness after durable sealing.
func TestRecoveryCoordinatorHelper(t *testing.T) {
	root := os.Getenv("SWARM_TEST_RECOVERY_ROOT")
	if root == "" {
		return
	}
	var r storageuse.Resource
	if err := json.Unmarshal([]byte(os.Getenv("SWARM_TEST_RECOVERY_RESOURCE")), &r); err != nil {
		t.Fatal(err)
	}
	storageuse.UserCacheDir = func() (string, error) { return root, nil }
	ctx, _, err := storageuse.Ensure(context.Background(), r.Repository)
	if err != nil {
		t.Fatal(err)
	}
	scope := storageuse.FromContext(ctx)
	if err := scope.AcquirePrepared(ctx, r); err != nil {
		t.Fatal(err)
	}
	reservation, err := scope.ReserveBoundary(ctx, []string{r.Location})
	if err != nil {
		t.Fatal(err)
	}
	boundary := exec.Command("sleep", "60")
	if err := boundary.Start(); err != nil {
		t.Fatal(err)
	}
	identity, err := storageuse.CaptureProcess(boundary.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := reservation.Seal(ctx, identity); err != nil {
		t.Fatal(err)
	}
	fmt.Println(boundary.Process.Pid)
	_ = boundary.Wait()
	fmt.Println("reaped")
	// The parent holds stdin open until it kills this coordinator.
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func interruptedRecoveryUse(t *testing.T, control string, r storageuse.Resource) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Linux process identities")
	}
	target := filepath.Join(filepath.Dir(control), "swarm-use")
	if control != target {
		if err := os.Rename(control, target); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRecoveryCoordinatorHelper$")
	cmd.Env = append(os.Environ(), "SWARM_TEST_RECOVERY_ROOT="+filepath.Dir(target), "SWARM_TEST_RECOVERY_RESOURCE="+string(data))
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	var pid int
	if _, err := fmt.Fscanln(out, &pid); err != nil {
		t.Fatal(err)
	}
	boundary, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = boundary.Kill() })
	// Kill the boundary first, then allow its coordinator to reap it, so proc
	// disappearance is deterministic even on hosts whose PID 1 leaves zombies.
	if err := boundary.Kill(); err != nil {
		t.Fatal(err)
	}
	var reaped string
	if _, err := fmt.Fscanln(out, &reaped); err != nil || reaped != "reaped" {
		t.Fatalf("boundary barrier: %s %v", reaped, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("coordinator was not killed")
	}
	// The helper intentionally never calls Scope.Finish: the use is interrupted.
	return target
}

func TestAppliedCleanupRecovery(t *testing.T) {
	o, _, r := reclaimFixture(t, "agent-build")
	o.ControlRoot = interruptedRecoveryUse(t, o.ControlRoot, r)
	before := reclamationSnapshot(t, o.ControlRoot)
	preview, err := PreviewReclamation(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Resources) != 1 || preview.Resources[0].Outcome != ReclaimRetained {
		t.Fatalf("%+v", preview)
	}
	if !reflect.DeepEqual(before, reclamationSnapshot(t, o.ControlRoot)) {
		t.Fatal("preview changed ledger")
	}
	result, err := ApplyReclamation(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Resources) != 1 || result.Resources[0].Outcome != ReclaimRetained {
		t.Fatalf("%+v", result)
	}
	observation, err := storageuse.Observe(context.Background(), o.ControlRoot, r, 16384, func(int64) error { return nil })
	if err != nil || observation.Active == nil || *observation.Active {
		t.Fatalf("%+v %v", observation, err)
	}
	if _, err := os.Stat(r.Location); err != nil {
		t.Fatal("recovered cache removed immediately", err)
	}
}

func seedFinishedHistory(t *testing.T, root string, r storageuse.Resource) string {
	t.Helper()
	raw, _ := json.Marshal(r)
	h := sha256.Sum256(raw)
	path := filepath.Join(root, hex.EncodeToString(h[:])+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	uses := map[string]bool{}
	for i := 0; i < 400; i++ {
		uses[fmt.Sprintf("%064x", i)] = true
	}
	v["Uses"] = uses
	raw, err = json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= 16384 {
		t.Fatal("fixture not oversized")
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReclamationCompactsHistoricalRecord(t *testing.T) {
	o, _, r := reclaimFixture(t, "agent-build")
	path := seedFinishedHistory(t, o.ControlRoot, r)
	before, _ := os.ReadFile(path)
	preview, err := PreviewReclamation(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range preview.Resources {
		if result.Outcome == ReclaimEligible {
			t.Fatal("oversized eligible")
		}
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("preview mutated evidence")
	}
	report, err := ApplyReclamation(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(r.Location); !os.IsNotExist(err) {
		t.Fatalf("not removed: %+v %v", report, err)
	}
}

func TestReclamationMalformedRecordIsLocal(t *testing.T) {
	for _, kind := range []string{"truncated", "version", "identity", "token", "nil", "trailing", "unknown", "symlink", "oversized-pending"} {
		t.Run(kind, func(t *testing.T) {
			o, m, bad := reclaimFixture(t, "agent-build")
			good := addReclaimResource(t, o, m, o.Scopes[0].Root, "validate-build")
			path := seedFinishedHistory(t, o.ControlRoot, bad)
			raw, _ := os.ReadFile(path)
			var v map[string]any
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "truncated":
				raw = []byte("{")
			case "version":
				v["Version"] = 2
			case "identity":
				v["Resource"].(map[string]any)["Identity"] = "wrong"
			case "token":
				v["Uses"] = map[string]bool{"bad": true}
			case "nil":
				v["Uses"] = nil
			case "trailing":
				raw = append(raw, []byte(" {}")...)
			case "unknown":
				v["Unknown"] = true
			case "oversized-pending":
				uses := map[string]bool{}
				for i := 0; i < 400; i++ {
					uses[fmt.Sprintf("%064x", i)] = false
				}
				v["Uses"] = uses
			}
			if kind != "truncated" && kind != "trailing" {
				raw, _ = json.Marshal(v)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if kind == "symlink" {
				target := path + ".target"
				if err := os.Rename(path, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			preview, err := PreviewReclamation(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			eligible := false
			for _, result := range preview.Resources {
				if result.Resource.Location == good.Location && result.Outcome == ReclaimEligible {
					eligible = true
				}
			}
			if !eligible {
				t.Fatalf("healthy preview ineligible: %+v", preview)
			}
			report, err := ApplyReclamation(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = os.Stat(good.Location); !os.IsNotExist(err) {
				t.Fatalf("healthy retained: %+v %v", report, err)
			}
			if _, err = os.Stat(bad.Location); err != nil {
				t.Fatal("bad resource removed", err)
			}
			after, _ := os.ReadFile(path)
			if string(raw) != string(after) {
				t.Fatal("invalid evidence rewritten")
			}
		})
	}
}

func TestReclamationBusyCompactionDoesNotStallOthers(t *testing.T) {
	o, m, busy := reclaimFixture(t, "agent-build")
	good := addReclaimResource(t, o, m, o.Scopes[0].Root, "validate-build")
	guard, err := m.AcquireMaintenance(context.Background(), busy)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	report, err := ApplyReclamation(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(good.Location); !os.IsNotExist(err) {
		t.Fatalf("healthy cache stalled: %+v %v", report, err)
	}
	if _, err = os.Stat(busy.Location); err != nil {
		t.Fatal("busy resource removed", err)
	}
}

func TestRetentionSnapshotSelectedLayout(t *testing.T) {
	for _, layout := range []coordination.RefLayout{coordination.BranchLayout, coordination.HiddenLayout} {
		for _, scenario := range []string{"selected", "counterpart", "missing-object", "default-fetch-failure", "ledger-fetch-failure", "invalid-trusted", "unreadable-trusted"} {
			t.Run(layout.Name()+"/"+scenario, func(t *testing.T) {
				o, _, r, _, remote := backendReclaimLayoutFixture(t, "github", "native-scratch", layout)
				root := o.Scopes[0].Root
				git := func(dir string, args ...string) string {
					t.Helper()
					cmd := exec.Command("git", args...)
					cmd.Dir = dir
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("git %v: %s %v", args, out, err)
					}
					return strings.TrimSpace(string(out))
				}
				// Local candidate policy deliberately disagrees with upstream authority.
				put(t, filepath.Join(root, ".swarm", "config.yaml"), retentionNamespaceConfig(layout.Counterpart().Name()))
				switch scenario {
				case "counterpart":
					sha := git(remote, "rev-parse", layout.StateRef(1))
					git(remote, "update-ref", layout.Counterpart().StateRef(1), sha)
				case "default-fetch-failure", "ledger-fetch-failure":
					realGit, err := exec.LookPath("git")
					if err != nil {
						t.Fatal(err)
					}
					// The trusted branch and ledger objects use distinct fetch targets.
					fetchTarget := "+refs/heads/main:refs/remotes/origin/main"
					if scenario == "ledger-fetch-failure" {
						fetchTarget = git(remote, "rev-parse", layout.StateRef(1))
					}
					bin := t.TempDir()
					script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = fetch ] && [ "${5-}" = '%s' ]; then
    echo 'fixture fetch refused' >&2
    exit 42
fi
exec '%s' "$@"
`, fetchTarget, strings.ReplaceAll(realGit, "'", "'\\''"))
					if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				case "missing-object":
					// A valid commit without state.json is an incomplete state object.
					sha := git(remote, "rev-parse", "refs/heads/main")
					git(remote, "update-ref", layout.StateRef(1), sha)
				case "invalid-trusted":
					seed := t.TempDir()
					git(seed, "clone", "-q", remote, ".")
					put(t, filepath.Join(seed, ".swarm", "config.yaml"), retentionNamespaceConfig("invalid"))
					git(seed, "add", ".swarm/config.yaml")
					git(seed, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "invalid config")
					git(seed, "push", "-q", "origin", "HEAD:main")
				case "unreadable-trusted":
					git(remote, "symbolic-ref", "HEAD", "refs/heads/missing")
				}
				b := Budget{Limits: DefaultLimits()}
				states, err := ReadRetentionSnapshot(context.Background(), o.Scopes[0], "", true, &b)
				if scenario == "selected" {
					if err != nil || len(states) != 1 || states[1] == nil {
						t.Fatalf("states=%v err=%v", states, err)
					}
				} else {
					if err == nil {
						t.Fatal("accepted incomplete authority")
					}
					if scenario == "ledger-fetch-failure" && err.Error() != "git fetch: exit status 42" {
						t.Fatal(err)
					}
					if scenario == "default-fetch-failure" && (!strings.Contains(err.Error(), "resolve ledger namespace from upstream default branch") || !strings.Contains(err.Error(), "fixture fetch refused")) {
						t.Fatal(err)
					}
					if scenario == "invalid-trusted" && (!strings.Contains(err.Error(), "resolve ledger namespace from upstream default branch") || !strings.Contains(err.Error(), "ledger_namespace")) {
						t.Fatal(err)
					}
					if scenario == "unreadable-trusted" && !strings.Contains(err.Error(), "resolve ledger namespace from upstream default branch") {
						t.Fatal(err)
					}
				}
				out, err := ApplyReclamation(context.Background(), o)
				if err != nil {
					t.Fatal(err)
				}
				want := ReclaimRetained
				if scenario == "selected" {
					want = ReclaimRemoved
				}
				if len(out.Resources) != 1 || out.Resources[0].Outcome != want {
					t.Fatalf("%+v", out)
				}
				if want == ReclaimRetained {
					if _, err := os.Stat(r.Location); err != nil {
						t.Fatal("resource lost", err)
					}
				}
			})
		}
	}
}

func retentionNamespaceConfig(namespace string) string {
	return `version: 1
default_agent: codex
default_gate: agent
execution:
  mode: isolated
  backend: native
security:
  require_ready_label: true
  ready_label: swarm:ready
lease:
  duration: 4h
agents:
  codex:
    binary: codex
ledger_namespace: ` + namespace + "\n"
}

// Scale fixtures use their own checkout as a local upstream. Give that upstream
// a code-only default commit separate from every state object's ancestry.
func seedInventoryTrustedDefault(t *testing.T, root string) {
	t.Helper()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	tree := git("mktree")
	sha := git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit-tree", tree, "-m", "trusted code default")
	git("update-ref", "refs/heads/fixture-default", sha)
	git("symbolic-ref", "HEAD", "refs/heads/fixture-default")
}

func storageFixtureTracker(t *testing.T, root, value string) {
	t.Helper()
	put(t, filepath.Join(root, ".swarm", "config.yaml"), "version: 1\ntracker: "+value+"\ndefault_agent: mock\ndefault_gate: none\nlease:\n  duration: 30m\nsecurity:\n  require_ready_label: true\n  ready_label: swarm:ready\nagents:\n  mock:\n    binary: git\n    harness: mock\n")
}

func TestReclamationBoundedDiscoveryProgress(t *testing.T) {
	for _, bound := range []string{"entries", "bytes"} {
		for _, uncertainty := range []string{"", "active", "retention", "symlink", "parent", "unselected"} {
			t.Run(bound+"/"+uncertainty, func(t *testing.T) {
				o, m, r := reclaimFixture(t, "agent-build")
				o.Limits = DefaultLimits()
				if bound == "entries" {
					o.Limits.Entries = 160
				} else {
					o.Limits.Bytes = 2 << 20
				}
				for i := 0; i < 200; i++ {
					put(t, filepath.Join(o.CacheRoot, "agent-build", fmt.Sprint(i), "go", "data"), "keep")
				}
				preview, err := PreviewReclamation(context.Background(), o)
				if err != nil {
					t.Fatal(err)
				}
				if preview.Complete || len(preview.DiscoveryReasons) == 0 {
					t.Fatalf("missing discovery exhaustion: %+v", preview)
				}
				if preview.DiscoveryCounters.Entries > o.Limits.Entries || preview.DiscoveryCounters.Bytes > o.Limits.Bytes {
					t.Fatal("budget exceeded")
				}
				switch uncertainty {
				case "active":
					if _, err := m.AcquireUse(context.Background(), r); err != nil {
						t.Fatal(err)
					}
				case "retention":
					o.Retention = nil
				case "unselected":
					r.Repository = strings.Repeat("a", 32)
					// A mismatched registration is created separately; both locations must remain protected.
					if _, err := m.AcquireUse(context.Background(), r); err != nil {
						t.Fatal(err)
					}
				case "symlink", "parent":
					path := r.Location
					if uncertainty == "parent" {
						path = filepath.Dir(path)
					}
					if err := os.Rename(path, path+"-saved"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(path+"-saved", path); err != nil {
						t.Fatal(err)
					}
				}
				report, err := ApplyReclamation(context.Background(), o)
				if err != nil {
					t.Fatalf("report=%+v error=%v", report, err)
				}
				if report.Complete || len(report.DiscoveryReasons) == 0 {
					t.Fatal("expected incomplete physical discovery")
				}
				if _, err := os.Stat(filepath.Join(o.CacheRoot, "agent-build", "0", "go", "data")); err != nil {
					t.Fatal("unregistered sentinel removed", err)
				}
				for _, result := range report.Resources {
					if result.Resource.Location != r.Location {
						continue
					}
					if uncertainty == "" && result.Outcome == ReclaimRemoved {
						if _, err := os.Stat(r.Location); !os.IsNotExist(err) {
							t.Fatal("leaf survived", err)
						}
						return
					}
					if uncertainty != "" && result.Outcome == ReclaimRetained && result.Reason != "" {
						if _, err := os.Lstat(r.Location); err != nil {
							t.Fatal("uncertain leaf removed", err)
						}
						return
					}
				}
				t.Fatalf("unexpected proven leaf outcome: %+v", report)
			})
		}
	}
}

func TestReclamationBoundedDiscoveryIncompleteLedger(t *testing.T) {
	o, m, r := reclaimFixture(t, "agent-build")
	o.Limits = DefaultLimits()
	o.Limits.Records = 1
	// Registration traversal cannot establish the conflict set within one record.
	addReclaimResource(t, o, m, r.Repository, "validate-build")
	report, err := ApplyReclamation(context.Background(), o)
	if err == nil || report.Complete {
		t.Fatalf("partial ledger accepted: %+v %v", report, err)
	}
	if _, err := os.Stat(r.Location); err != nil {
		t.Fatal("partial ledger deleted leaf", err)
	}
}
