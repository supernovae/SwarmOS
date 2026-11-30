package lease

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/tracker"
)

type repairGitHubTracker struct{ tracker.Tracker }

func (repairGitHubTracker) BackendName() string { return "github (fixture)" }

type repairFaultStore struct {
	*coordination.GitStore
	loadErr error
	publish func(context.Context, int, string, []byte, string, string, string) (string, error)
	writes  int
}

func (s *repairFaultStore) Load(ctx context.Context, n int) ([]byte, string, error) {
	if s.loadErr != nil {
		return nil, "", s.loadErr
	}
	return s.GitStore.Load(ctx, n)
}

func (s *repairFaultStore) CompareAndSwapAndPublishExpected(ctx context.Context, n int, rev string, raw []byte, branch, head, predecessor string) (string, error) {
	s.writes++
	return s.publish(ctx, n, rev, raw, branch, head, predecessor)
}

const repairFixtureReport = "Original repair report.\n"

func newRepairOutputFixture(t *testing.T) (*reconciliationFixture, *repairFaultStore) {
	t.Helper()
	f := newReconciliationFixture(t, "false")
	f.m.tracker = repairGitHubTracker{f.tr}
	store := f.m.Store().(*coordination.GitStore)
	wrapper := &repairFaultStore{GitStore: store, publish: store.CompareAndSwapAndPublishExpected}
	f.m.SetStore(f.m.repoRoot, wrapper)
	f.git(f.path, "reset", "--hard", f.a)
	f.write(f.path, "repaired.txt", "finished\n")
	f.git(f.path, "add", "repaired.txt")
	f.git(f.path, "commit", "-m", "reserved repair")
	f.b = f.git(f.path, "rev-parse", "HEAD")
	f.write(f.path, ".swarm/active/IMPLEMENTATION.md", repairFixtureReport)
	return f, wrapper
}

func repairFixtureArtifact(st *IssueState, candidate string) contract.Artifact {
	md := ReviewBindings(st)
	md["head_sha"] = candidate
	return contract.Artifact{Type: contract.ArtifactImplementation, Producer: "mock:developer", Verdict: "PASS", Summary: "Repaired", Body: strings.TrimSpace(repairFixtureReport), Metadata: md}
}

func reservedRepairFixture(t *testing.T) (*reconciliationFixture, string, *repairFaultStore) {
	t.Helper()
	f, wrapper := newRepairOutputFixture(t)
	st, err := f.m.ReserveValidationRepair(t.Context(), f.n, "local-dev")
	if err != nil {
		t.Fatal(err)
	}
	art := repairFixtureArtifact(st, f.b)
	// Saving the result must succeed while the ledger cannot be read.
	wrapper.loadErr = errors.New("ledger observation interrupted")
	if _, err := f.m.SaveRepairCompletion(t.Context(), st, f.n, "local-dev", st.RepairRetryReservation.ID, f.b, "another observation", art); !errors.Is(err, ErrClaimFence) {
		t.Fatalf("accepted a report that differed from the observation: %v", err)
	}
	selector, err := f.m.SaveRepairCompletion(t.Context(), st, f.n, "local-dev", st.RepairRetryReservation.ID, f.b, repairFixtureReport, art)
	wrapper.loadErr = nil
	if err != nil {
		t.Fatal(err)
	}
	return f, selector, wrapper
}

func TestDeveloperRepairSettlement(t *testing.T) {
	unknown := fmt.Errorf("push acknowledgement lost: %w", coordination.ErrPublicationUnknown)
	unavailable := errors.New("ledger observation unavailable")
	t.Run("lost acknowledgement", func(t *testing.T) {
		f, selector, store := reservedRepairFixture(t)
		store.publish = func(ctx context.Context, n int, rev string, raw []byte, branch, head, predecessor string) (string, error) {
			if _, err := store.GitStore.CompareAndSwapAndPublishExpected(ctx, n, rev, raw, branch, head, predecessor); err != nil {
				return "", err
			}
			store.loadErr = unavailable
			return "", unknown
		}
		if _, err := f.m.RecoverRepairCompletion(t.Context(), f.n, "local-dev", selector); !errors.Is(err, unknown) || !errors.Is(err, unavailable) {
			t.Fatalf("ambiguous acknowledgement: %v", err)
		}
		pending, err := f.m.InspectCheckpointCompletion(t.Context(), f.n)
		if err != nil || pending.RepairSelector() != selector {
			t.Fatalf("receipt was removed before confirmation: %v", err)
		}
		store.loadErr = nil
		raw, rev, err := store.Load(t.Context(), f.n)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			st, err := f.m.RecoverRepairCompletion(t.Context(), f.n, "local-dev", selector)
			if err != nil || st.HeadSHA != f.b || st.ValidationRepairCount != 1 || st.RepairRetryReservation != nil ||
				VerifyTrustedImplementation(st, f.b, pending.Tree, f.branch) != nil {
				t.Fatalf("acknowledged replay failed: %v", err)
			}
			after, afterRev, err := store.Load(t.Context(), f.n)
			if err != nil || afterRev != rev || string(after) != string(raw) || store.writes != 1 {
				t.Fatalf("acknowledged replay changed authoritative state: %v writes=%d", err, store.writes)
			}
			if head := f.git(f.remote, "rev-parse", "refs/heads/"+f.branch); head != f.b {
				t.Fatalf("remote candidate changed: %s", head)
			}
		}
		f.write(f.path, ".swarm/active/IMPLEMENTATION.md", "Replay report changed.\n")
		if _, err := f.m.RecoverRepairCompletion(t.Context(), f.n, "local-dev", selector); !errors.Is(err, ErrClaimFence) {
			t.Fatalf("accepted changed report after receipt cleanup: %v", err)
		}
	})

	t.Run("unlanded write", func(t *testing.T) {
		f, selector, store := reservedRepairFixture(t)
		store.publish = func(ctx context.Context, n int, rev string, raw []byte, branch, head, predecessor string) (string, error) {
			if store.writes == 1 {
				return "", unknown
			}
			return store.GitStore.CompareAndSwapAndPublishExpected(ctx, n, rev, raw, branch, head, predecessor)
		}
		st, err := f.m.RecoverRepairCompletion(t.Context(), f.n, "local-dev", selector)
		if err != nil || st.HeadSHA != f.b || st.ValidationRepairCount != 1 || store.writes != 2 {
			t.Fatalf("intact reservation did not settle after bounded retry: %v writes=%d", err, store.writes)
		}
	})

	for _, scenario := range []string{"dirty", "candidate", "report", "claim", "expired", "reservation", "approval", "plan", "policy", "remote unavailable", "inconsistent refs", "settled ledger only"} {
		t.Run(scenario, func(t *testing.T) {
			f, selector, store := reservedRepairFixture(t)
			ctx := t.Context()
			editState := func(edit func(*IssueState)) {
				t.Helper()
				st, rev, err := f.m.load(ctx, f.n)
				if err != nil {
					t.Fatal(err)
				}
				edit(st)
				raw, err := marshalCoordinatorState(st)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.CompareAndSwap(ctx, f.n, rev, raw); err != nil {
					t.Fatal(err)
				}
			}
			switch scenario {
			case "dirty":
				f.write(f.path, "repaired.txt", "dirty")
			case "candidate":
				f.git(f.path, "commit", "--amend", "-m", "different object")
			case "report":
				f.write(f.path, ".swarm/active/IMPLEMENTATION.md", "different report")
			case "claim":
				editState(func(st *IssueState) { st.Lease.ClaimID = "successor" })
			case "expired":
				expires := f.state().Lease.ExpiresAt
				f.m.SetNowFunc(func() time.Time { return expires })
			case "reservation":
				editState(func(st *IssueState) { st.RepairRetryReservation.ID = strings.Repeat("1", 64) })
			case "approval":
				editState(func(st *IssueState) { st.ApprovedBy = "other-approver" })
			case "plan":
				editState(func(st *IssueState) {
					for i := range st.Artifacts {
						if st.Artifacts[i].Type == contract.ArtifactDesign {
							st.Artifacts[i].Body = "changed plan"
						}
					}
				})
			case "policy":
				editState(func(st *IssueState) { st.PolicyDigest = strings.Repeat("b", 64) })
			case "remote unavailable":
				prev := f.m.upstreamRemote
				f.m.upstreamRemote = "unavailable"
				defer func() { f.m.upstreamRemote = prev }()
			case "inconsistent refs":
				f.git(f.path, "push", "origin", "HEAD:refs/heads/"+f.branch)
			case "settled ledger only":
				// Complete the atomic transaction, lose its acknowledgement,
				// then make the branch and ledger disagree before replay.
				store.publish = func(ctx context.Context, n int, rev string, raw []byte, branch, head, predecessor string) (string, error) {
					if _, err := store.GitStore.CompareAndSwapAndPublishExpected(ctx, n, rev, raw, branch, head, predecessor); err != nil {
						return "", err
					}
					f.git(f.remote, "update-ref", "refs/heads/"+branch, predecessor, head)
					return "", unknown
				}
				if _, err := f.m.RecoverRepairCompletion(ctx, f.n, "local-dev", selector); !errors.Is(err, ErrClaimFence) {
					t.Fatalf("inconsistent acknowledged state: %v", err)
				}
			}
			_, before, err := store.Load(ctx, f.n)
			if err != nil {
				t.Fatal(err)
			}
			branch := f.git(f.remote, "rev-parse", "refs/heads/"+f.branch)
			writes := store.writes
			if _, err = f.m.RecoverRepairCompletion(ctx, f.n, "local-dev", selector); err == nil {
				t.Fatal("unverifiable candidate accepted")
			}
			_, after, err := store.Load(ctx, f.n)
			if err != nil || before != after || store.writes != writes || branch != f.git(f.remote, "rev-parse", "refs/heads/"+f.branch) {
				t.Fatalf("refusal changed refs: %v", err)
			}
			receipt, err := f.m.InspectCheckpointCompletion(ctx, f.n)
			if err != nil || receipt.RepairSelector() != selector {
				t.Fatalf("refusal dropped local evidence: %v", err)
			}
		})
	}

	t.Run("successor wins CAS", func(t *testing.T) {
		f, selector, store := reservedRepairFixture(t)
		var successorRev string
		successorHead := f.git(f.path, "commit-tree", f.b+"^{tree}", "-p", f.a, "-m", "successor checkpoint")
		store.publish = func(ctx context.Context, n int, rev string, raw []byte, branch, head, predecessor string) (string, error) {
			st, actualRev, err := f.m.load(ctx, n)
			if err != nil || actualRev != rev || predecessor != f.a {
				t.Fatalf("transaction lost original observation: %v", err)
			}
			st.Lease.ClaimID = "successor"
			st.HeadSHA = successorHead
			st.RepairRetryReservation = nil
			next, err := marshalCoordinatorState(st)
			if err != nil {
				t.Fatal(err)
			}
			successorRev, err = store.GitStore.CompareAndSwapAndPublishExpected(ctx, n, rev, next, branch, successorHead, predecessor)
			if err != nil {
				t.Fatal(err)
			}
			return store.GitStore.CompareAndSwapAndPublishExpected(ctx, n, rev, raw, branch, head, predecessor)
		}
		if _, err := f.m.RecoverRepairCompletion(t.Context(), f.n, "local-dev", selector); !errors.Is(err, ErrClaimFence) || !errors.Is(err, coordination.ErrConflict) {
			t.Fatalf("successor conflict: %v", err)
		}
		st, rev, err := f.m.load(t.Context(), f.n)
		if err != nil || rev != successorRev || st.HeadSHA != successorHead || store.writes != 1 ||
			f.git(f.remote, "rev-parse", fmt.Sprintf("refs/heads/%s", f.branch)) != successorHead {
			t.Fatalf("successor was overwritten: %v", err)
		}
	})
}
