package lease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/supernovae/swarmos/internal/testutil/gitfixture"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
)

func TestHumanPlanKeptOnPolicyChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		keep   bool
		reason string
	}{
		{"kept", true, "policy files changed"},
		{"agent verdict", false, "policy files changed"},
		{"nonancestor", false, "base not an ancestor"},
		{"WorkUnit edit", false, "WorkUnit changed"},
		{"gate changes to agent", false, "policy files changed"},
		{"linked PR", false, "policy files changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			m, lt, issue := testManager(t)
			git := func(args ...string) {
				t.Helper()
				cmd := gitfixture.Command(t, "", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.test"}, args...)...)
				cmd.Dir = m.repoRoot
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v %s", args, err, out)
				}
			}
			commit := func(name, body string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(filepath.Join(m.repoRoot, name)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(m.repoRoot, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				git("add", name)
				git("commit", "-m", "change "+name)
			}
			workflow := ".swarm/workflows/feature.yaml"
			if tc.name == "gate changes to agent" {
				// The human gate comes from the workflow, so the new policy can lower it.
				commit(workflow, "name: feature\ndefault_gate: human\nsteps:\n  - name: design\n    role: planner\n    artifact: design\n")
				issue.Body = strings.Replace(issue.Body, "gate: human\n", "", 1)
				if _, err := lt.UpdateIssueBody(ctx, issue.Number, issue.Body); err != nil {
					t.Fatal(err)
				}
				if st, err := m.ApproveTask(ctx, issue.Number, "local-dev"); err != nil || st.EffectiveGate != contract.GateHuman {
					t.Fatalf("workflow human gate: %v", err)
				}
			}
			if _, err := m.Acquire(ctx, issue.Number, "local-dev", "mock", "plan", time.Hour, 1); err != nil {
				t.Fatal(err)
			}
			for _, a := range []contract.Artifact{{Type: contract.ArtifactDesign, Producer: "mock", Summary: "plan", Body: "plan body"}, {Type: contract.ArtifactTestPlan, Producer: "mock", Summary: "tests", Body: "test body"}} {
				if _, err := m.UpdateArtifact(ctx, issue.Number, "local-dev", a); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := m.RecordHumanReview(ctx, issue.Number, "APPROVED", "reviewed"); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Release(ctx, issue.Number, "local-dev", "test"); err != nil {
				t.Fatal(err)
			}
			st, rev, err := m.load(ctx, issue.Number)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "agent verdict":
				st.Artifacts[2].Metadata["kind"] = "agent"
				st.Artifacts[2].Metadata["review_source"] = "authenticated-agent"
			case "linked PR":
				st.PRNumber = 37
			}
			st.Artifacts = append(st.Artifacts, contract.Artifact{Type: contract.ArtifactImplementation, Body: "old implementation"}, contract.Artifact{Type: contract.ArtifactValidation, Body: "old validation"})
			if _, err := m.save(ctx, issue.Number, rev, st); err != nil {
				t.Fatal(err)
			}
			if tc.name == "nonancestor" {
				git("checkout", "--orphan", "sibling")
			}
			if tc.name == "gate changes to agent" {
				commit(workflow, "name: feature\ndefault_gate: agent\nsteps:\n  - name: design\n    role: planner\n    artifact: design\n")
			} else {
				commit(".swarm/rules/new.md", "new rule\n")
			}
			if tc.name == "WorkUnit edit" {
				issue.Body = strings.Replace(issue.Body, "Harden coordination state", "Changed task", 1)
				if _, err := lt.UpdateIssueBody(ctx, issue.Number, issue.Body); err != nil {
					t.Fatal(err)
				}
			}
			st, err = m.ApproveTask(ctx, issue.Number, "local-dev")
			if err != nil {
				t.Fatal(err)
			}
			wu, err := contract.ParseWorkUnitFromIssue(issue.Number, issue.Title, issue.Body)
			if err != nil {
				t.Fatal(err)
			}
			if st.CarryReason != tc.reason {
				t.Fatalf("carry reason = %q, want %q", st.CarryReason, tc.reason)
			}
			if !errors.Is(VerifyApproval(st, wu), ErrApprovalRequired) {
				t.Fatal("stale approval accepted on the new policy")
			}
			if _, superseded := SupersededReview(st); superseded != tc.keep {
				t.Fatalf("superseded = %t, want %t", superseded, tc.keep)
			}
			if tc.name == "linked PR" {
				if len(st.Artifacts) != 3 {
					t.Fatalf("PR branch changed: %+v", st.Artifacts)
				}
				return
			}
			if !tc.keep {
				if len(st.Artifacts) != 0 || len(st.Attestations) != 0 || st.ApprovalTransition != nil {
					t.Fatalf("ineligible evidence retained: %+v", st)
				}
				return
			}

			if len(st.Artifacts) != 3 || st.Artifacts[0].Body != "plan body" || st.Artifacts[1].Body != "test body" || st.Artifacts[2].Type != contract.ArtifactReview {
				t.Fatalf("plan not kept byte-for-byte: %+v", st.Artifacts)
			}
			if st.Artifacts[2].Metadata["superseded_by"] != "policy files changed" || st.ApprovalTransition != nil {
				t.Fatalf("review not superseded: %+v", st.Artifacts[2].Metadata)
			}
			if !slices.Contains(st.ChangedPolicyPaths, ".swarm/rules/new.md") {
				t.Fatalf("changed paths = %v", st.ChangedPolicyPaths)
			}
			var human *HumanPlanApprovalError
			if !errors.As(VerifyApproval(st, wu), &human) {
				t.Fatal("kept plan did not ask for a human review")
			}
			rebound := func(mutate func(md map[string]string)) error {
				raw, _ := json.Marshal(st)
				var copy IssueState
				if err := json.Unmarshal(raw, &copy); err != nil {
					t.Fatal(err)
				}
				md := copy.Artifacts[2].Metadata
				md["base_sha"], md["policy_digest"], md["policy_tree_digest"] = copy.BaseSHA, copy.PolicyDigest, copy.PolicyTreeDigest
				mutate(md)
				return VerifyApproval(&copy, wu)
			}
			if err := rebound(func(map[string]string) {}); !errors.Is(err, ErrApprovalRequired) {
				t.Fatal("superseded marker alone did not reject a rebound review")
			}
			if err := rebound(func(md map[string]string) { delete(md, "superseded_by") }); err != nil {
				t.Fatalf("control: rebound review without marker: %v", err)
			}
			if err := rebound(func(md map[string]string) {
				delete(md, "superseded_by")
				md["kind"], md["review_source"] = "agent", "authenticated-agent"
			}); !errors.Is(err, ErrApprovalRequired) {
				t.Fatal("agent verdict satisfied the human gate")
			}

			st, err = m.RecordHumanReview(ctx, issue.Number, "APPROVED", "re-reviewed")
			if err != nil {
				t.Fatal(err)
			}
			if _, superseded := SupersededReview(st); superseded || st.CarryReason != "" || VerifyApproval(st, wu) != nil {
				t.Fatalf("fresh human review did not satisfy the gate: %+v", st)
			}
		})
	}
}

func TestPolicyRefreshMigration(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"changed policy", "lower policy gate", "equivalent base", "legacy policy tree"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			m, local, issue := testManager(t)
			n := issue.Number
			refreshFixtureRemote(t, m.repoRoot)
			if kind == "lower policy gate" {
				issue.Body = strings.Replace(issue.Body, "gate: human\n", "", 1)
				if _, err := local.UpdateIssueBody(ctx, n, issue.Body); err != nil {
					t.Fatal(err)
				}
				name := ".swarm/config.yaml"
				config, err := os.ReadFile(filepath.Join(m.repoRoot, name))
				if err != nil {
					t.Fatal(err)
				}
				refreshFixtureCommit(t, m.repoRoot, name, strings.Replace(string(config), "default_gate: agent", "default_gate: human", 1))
				refreshFixtureGit(t, m.repoRoot, "push", "origin", "HEAD:refs/heads/main")
				if _, err := m.ApproveTask(ctx, n, "local-dev"); err != nil {
					t.Fatal(err)
				}
			}
			base := refreshFixtureGit(t, m.repoRoot, "rev-parse", "HEAD")
			if _, err := m.Acquire(ctx, n, "local-dev", "mock", "plan", time.Hour, 1); err != nil {
				t.Fatal(err)
			}
			for _, a := range []contract.Artifact{
				{Type: contract.ArtifactDesign, Producer: "mock", Summary: "plan", Body: "reviewed plan"},
				{Type: contract.ArtifactTestPlan, Producer: "mock", Summary: "tests", Body: "reviewed tests"},
			} {
				if _, err := m.UpdateArtifact(ctx, n, "local-dev", a); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := m.RecordHumanReview(ctx, n, "APPROVED", "original decision"); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Release(ctx, n, "local-dev", "test release"); err != nil {
				t.Fatal(err)
			}
			taskPath := filepath.Join(t.TempDir(), "task")
			refreshFixtureGit(t, m.repoRoot, "worktree", "add", "-b", "task", taskPath, base)
			head := refreshFixtureCommit(t, taskPath, "task.txt", "checkpoint\n")
			old, rev, err := m.load(ctx, n)
			if err != nil {
				t.Fatal(err)
			}
			old.Branch, old.HeadSHA, old.CheckpointHeads = "task", head, []string{head}
			if kind == "legacy policy tree" {
				old.PolicyTreeDigest = ""
			}
			if _, err := m.save(ctx, n, rev, old); err != nil {
				t.Fatal(err)
			}
			other, err := local.CreateIssue(ctx, "Other task", testWorkUnit(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.ApproveTask(ctx, other.Number, "local-dev"); err != nil {
				t.Fatal(err)
			}
			_, otherRev, err := m.load(ctx, other.Number)
			if err != nil {
				t.Fatal(err)
			}

			switch kind {
			case "changed policy":
				name := ".swarm/config.yaml"
				config, err := os.ReadFile(filepath.Join(m.repoRoot, name))
				if err != nil {
					t.Fatal(err)
				}
				refreshFixtureCommit(t, m.repoRoot, name, strings.Replace(string(config), "security:\n", "security:\n  independent_review: true\n", 1))
			case "lower policy gate":
				name := ".swarm/config.yaml"
				config, err := os.ReadFile(filepath.Join(m.repoRoot, name))
				if err != nil {
					t.Fatal(err)
				}
				refreshFixtureCommit(t, m.repoRoot, name, strings.Replace(string(config), "default_gate: human", "default_gate: agent", 1))
			default:
				refreshFixtureCommit(t, m.repoRoot, "baseline.txt", "new base, same policy\n")
			}
			refreshFixtureGit(t, m.repoRoot, "push", "origin", "HEAD:refs/heads/main")
			preview, err := m.PreviewPolicyRefresh(ctx, n)
			if err != nil || preview.Expect == "" || preview.Target.Base == base {
				t.Fatalf("preview %+v: %v", preview, err)
			}
			out, err := m.ApplyPolicyRefresh(ctx, n, "local-dev", preview.Expect)
			if err != nil || out.Result != "refreshed" {
				t.Fatalf("apply %+v: %v", out, err)
			}
			st, afterRev, err := m.load(ctx, n)
			if err != nil || st.HeadSHA != head || st.Branch != "task" || !slices.Equal(st.CheckpointHeads, []string{head}) {
				t.Fatalf("checkpoint not preserved: %+v %v", st, err)
			}
			wu, err := contract.ParseWorkUnitFromIssue(n, issue.Title, issue.Body)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "changed policy", "lower policy gate":
				if _, ok := SupersededReview(st); !ok || st.EffectiveGate != contract.GateHuman || !errors.Is(VerifyApproval(st, wu), ErrApprovalRequired) {
					t.Fatalf("old decision still usable: %+v", st.Artifacts)
				}
			case "equivalent base":
				if err := VerifyApproval(st, wu); err != nil {
					t.Fatalf("equivalent policy did not carry valid approval: %v", err)
				}
			case "legacy policy tree":
				if len(st.Artifacts) != 0 || st.ApprovalTransition != nil || !errors.Is(VerifyApproval(st, wu), ErrApprovalRequired) {
					t.Fatalf("legacy review was carried: %+v", st)
				}
			}

			firstProjection, err := local.ListComments(ctx, n)
			if err != nil {
				t.Fatal(err)
			}
			current, err := m.PreviewPolicyRefresh(ctx, n)
			if err != nil || current.Expect == "" || current.Action != fmt.Sprintf("swarm issue status %d", n) {
				t.Fatalf("current checkpoint preview %+v: %v", current, err)
			}
			for _, token := range []string{preview.Expect, current.Expect} {
				retry, err := m.ApplyPolicyRefresh(ctx, n, "local-dev", token)
				if err != nil || retry.Result != "unchanged" {
					t.Fatalf("retry %+v: %v", retry, err)
				}
			}
			after, retryRev, err := m.load(ctx, n)
			if err != nil || retryRev != afterRev || !after.ApprovedAt.Equal(st.ApprovedAt) {
				t.Fatalf("retry wrote approval again: %s -> %s: %v", afterRev, retryRev, err)
			}
			projections, err := local.ListComments(ctx, n)
			if err != nil || !reflect.DeepEqual(firstProjection, projections) {
				t.Fatalf("retry changed projections: %v", err)
			}
			if _, nowOther, err := m.load(ctx, other.Number); err != nil || nowOther != otherRev {
				t.Fatalf("refresh changed the other issue: %v", err)
			}

			if kind == "changed policy" {
				if _, err := m.RecordHumanReview(ctx, n, "APPROVED", "own review"); !errors.Is(err, ErrPlanApprovalRequired) {
					t.Fatalf("claim owner's verdict accepted: %v", err)
				}
				m.tracker = local.WithUser("independent-maintainer", "OWNER")
				st, err = m.RecordHumanReview(ctx, n, "APPROVED", "current policy and plan")
				if err != nil || VerifyApproval(st, wu) != nil {
					t.Fatalf("independent review failed: %v", err)
				}
				for _, kind := range []contract.ArtifactType{contract.ArtifactDesign, contract.ArtifactTestPlan} {
					raw, err := json.Marshal(st)
					if err != nil {
						t.Fatal(err)
					}
					var edited IssueState
					if err := json.Unmarshal(raw, &edited); err != nil {
						t.Fatal(err)
					}
					for i := range edited.Artifacts {
						if a := &edited.Artifacts[i]; a.Type == kind {
							a.Body += "\nchanged"
						}
					}
					if !errors.Is(VerifyApproval(&edited, wu), ErrApprovalRequired) {
						t.Fatalf("old review accepted changed %s artifact", kind)
					}
				}
			}
		})
	}
}
