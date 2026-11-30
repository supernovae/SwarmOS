package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/supernovae/swarmos/internal/agent"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/validation"
	"github.com/supernovae/swarmos/internal/workflow"
	"gopkg.in/yaml.v3"
)

type repairRecoveryRunner struct {
	agent.Runner
	remote, blocked     string
	developers, testers int
	blockedRepair       bool
}

const repairReport = "Repair the test fixture behavior."

func (r *repairRecoveryRunner) Run(ctx context.Context, req agent.RunRequest) (*agent.RunResult, error) {
	result, err := r.Runner.Run(ctx, req)
	if err != nil {
		return result, err
	}
	switch req.Role {
	case "developer":
		r.developers++
		if r.developers == 1 {
			break
		}
		if !r.blockedRepair {
			if err = req.CheckImport(ctx, []string{"repaired.txt"}, nil); err != nil {
				return nil, err
			}
			if err = os.WriteFile(filepath.Join(req.WorktreePath, "repaired.txt"), []byte("exact repair\n"), 0600); err != nil {
				return nil, err
			}
		}
		report := repairReport
		if r.blockedRepair {
			report = "Status: BLOCKED - missing fixture output"
		}
		if err = os.WriteFile(filepath.Join(req.WorktreePath, ".swarm/active/IMPLEMENTATION.md"), []byte(report+"\n"), 0600); err != nil {
			return nil, err
		}
		if r.blockedRepair {
			break
		}
		// The candidate bytes are already in the managed worktree. The same
		// Git repo returns after this interaction, with its refs intact.
		err = os.Rename(r.remote, r.blocked)
	case "tester":
		r.testers++
		report := "VERDICT: FAIL\nmissing required behavior"
		if r.testers > 1 {
			data, err := os.ReadFile(filepath.Join(req.WorktreePath, "repaired.txt"))
			if err != nil || string(data) != "exact repair\n" {
				return nil, fmt.Errorf("tester did not find the retained repair: %v", err)
			}
			const evidence = `{"version":1,"criteria":[{"index":1,"criterion":"Produce a checked checkpoint","status":"met","evidence":"Verified the exact repair bytes"}]}`
			report = "VERDICT: PASS\n" + validation.AcceptanceEvidenceStart + "\n" + evidence + "\n" + validation.AcceptanceEvidenceEnd
		}
		err = os.WriteFile(filepath.Join(req.WorktreePath, ".swarm/active/VALIDATION.md"), []byte(report), 0600)
	}
	return result, err
}

func TestDeveloperRepairRecoveryCLI(t *testing.T) {
	t.Run("unsupported selectors", func(t *testing.T) {
		for _, tc := range []struct {
			flags []string
			fork  bool
		}{
			{flags: []string{"1"}},
			{flags: []string{"--next", "--phase", "implement"}},
			{flags: []string{"1", "--phase", "implement", "--dry-run"}},
			{flags: []string{"1", "--phase", "implement", "--handoff"}},
			{flags: []string{"1", "--phase", "implement", "--recover-plan-retry", "other"}},
			{flags: []string{"1", "--phase", "implement", "--candidate-head", "head"}},
			{flags: []string{"1", "--phase", "implement", "--developer-instructions", "other"}},
			{flags: []string{"1", "--phase", "implement"}, fork: true},
		} {
			cmd := newWorkCmd(&RootOptions{Fork: tc.fork})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(append(tc.flags, "--recover-repair", strings.Repeat("a", 64)))
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--recover-repair requires") {
				t.Fatalf("accepted conflicting selector %v: %v", tc.flags, err)
			}
		}
	})

	t.Run("ordinary repair failure", func(t *testing.T) {
		f, n, script, _, run := recoveryCommandFixture(t, "github", "none", 1)
		runner := &repairRecoveryRunner{Runner: script, blockedRepair: true}
		f.resolverRunner = func(string, *contract.SwarmConfig, bool) (agent.Runner, error) { return runner, nil }
		out, err := run("issue", "work", strconv.Itoa(n), "--agent", "mock", "--progress=false")
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("rerun with swarm issue work %d --phase implement", n)) || runner.developers != 2 {
			t.Fatalf("missing ordinary rerun: %v %s", err, out)
		}
	})

	t.Run("interrupted settlement read", func(t *testing.T) {
		f, n, script, _, run := recoveryCommandFixture(t, "github", "none", 1, func(f *cliFixture) {
			cfg, err := harness.LoadConfig(f.root)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Agents["mock"] = contract.AgentConfig{Binary: "mock"}
			cfg.Roles = map[string]string{"tester": "mock"}
			raw, err := yaml.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.root, ".swarm/config.yaml"), raw, 0600); err != nil {
				t.Fatal(err)
			}
		})
		number := strconv.Itoa(n)
		remote := prGit(t, f.root, "remote", "get-url", "origin")
		runner := &repairRecoveryRunner{Runner: script, remote: remote, blocked: remote + ".blocked"}
		f.resolverRunner = func(string, *contract.SwarmConfig, bool) (agent.Runner, error) { return runner, nil }
		out, runErr := run("issue", "work", number, "--agent", "mock", "--json", "--progress=false")
		if err := os.Rename(runner.blocked, remote); err != nil {
			t.Fatalf("fault did not follow repair import: %v, work: %v %s", err, runErr, out)
		}
		var failure struct {
			Next *NextAction `json:"next_action"`
		}
		if err := json.Unmarshal([]byte(out), &failure); !errors.Is(runErr, workflow.ErrRepairRecovery) || err != nil || failure.Next == nil ||
			failure.Next.Reason != ReasonRepairRecovery || !strings.Contains(strings.Join(failure.Next.Argv, " "), "--recover-repair ") {
			t.Fatalf("missing explicit recovery command: %v %s", runErr, out)
		}
		raw, priorRev, err := f.manager.Store().Load(t.Context(), n)
		if err != nil {
			t.Fatal(err)
		}
		var prior lease.IssueState
		if err := json.Unmarshal(raw, &prior); err != nil {
			t.Fatal(err)
		}
		if prior.RepairRetryReservation == nil || prior.ValidationRepairCount != 1 || runner.developers != 2 || runner.testers != 1 {
			t.Fatalf("unexpected interrupted state: charges=%d developers=%d testers=%d", prior.ValidationRepairCount, runner.developers, runner.testers)
		}
		receipt, err := f.manager.InspectCheckpointCompletion(t.Context(), n)
		if err != nil || receipt.RepairSelector() == "" || receipt.Candidate == prior.HeadSHA {
			t.Fatalf("repair evidence missing: %v", err)
		}
		status := func() *NextAction {
			t.Helper()
			out, err := run("issue", "status", number, "--json")
			var doc struct {
				Issues []struct {
					Next *NextAction `json:"next_action"`
				} `json:"issues"`
			}
			if err != nil || json.Unmarshal([]byte(out), &doc) != nil || len(doc.Issues) != 1 {
				t.Fatalf("status: %v %s", err, out)
			}
			return doc.Issues[0].Next
		}
		if action := status(); !reflect.DeepEqual(action, failure.Next) {
			t.Fatalf("status and error disagree: %+v versus %+v", action, failure.Next)
		}
		if _, err := run("issue", "work", number, "--progress=false"); !reflect.DeepEqual(nextActionOf(err), failure.Next) || runner.developers != 2 {
			t.Fatalf("ordinary work did not stop for receipt: %v", err)
		}
		if _, rev, err := f.manager.Store().Load(t.Context(), n); err != nil || rev != priorRev {
			t.Fatalf("status or ordinary work changed the ledger: %s %v", rev, err)
		}
		args := append(append([]string{}, failure.Next.Argv[1:]...), "--json")
		recover := func() *NextAction {
			t.Helper()
			out, err := run(args...)
			var doc struct {
				Kind string      `json:"kind"`
				Next *NextAction `json:"next_action"`
			}
			if err != nil || json.Unmarshal([]byte(out), &doc) != nil || doc.Kind != "repair-recovery" || doc.Next == nil {
				t.Fatalf("rendered recovery: %v %s", err, out)
			}
			return doc.Next
		}
		next := recover()
		st, err := f.manager.GetCurrentState(t.Context(), n)
		if err != nil || st.HeadSHA != receipt.Candidate || st.RepairRetryReservation != nil || st.ValidationRepairCount != 1 || st.PRNumber != 0 {
			t.Fatalf("settled repair state: %v", err)
		}
		if got := prGit(t, remote, "rev-parse", "refs/heads/"+st.Branch); got != receipt.Candidate {
			t.Fatalf("published %s, want %s", got, receipt.Candidate)
		}
		var implementations int
		for _, art := range st.Artifacts {
			if art.Type == contract.ArtifactValidation && art.Metadata["head_sha"] == st.HeadSHA {
				t.Fatal("settlement recorded validation")
			}
			if art.Type == contract.ArtifactImplementation {
				implementations++
				if art.Producer != receipt.Artifact.Producer || art.Body != receipt.Artifact.Body ||
					lease.VerifyTrustedImplementation(st, receipt.Candidate, receipt.Tree, receipt.Branch) != nil {
					t.Fatalf("original developer evidence changed: %+v", art)
				}
			}
		}
		if implementations != 1 {
			t.Fatalf("implementation artifacts: %d", implementations)
		}
		if receipt, err := f.manager.InspectCheckpointCompletion(t.Context(), n); err != nil || receipt != nil {
			t.Fatalf("settled receipt retained: %v", err)
		}
		_, settledRev, err := f.manager.Store().Load(t.Context(), n)
		if err != nil {
			t.Fatal(err)
		}
		recover()
		if _, rev, err := f.manager.Store().Load(t.Context(), n); err != nil || rev != settledRev || runner.developers != 2 || runner.testers != 1 {
			t.Fatalf("replay changed state or ran a role: %s %v", rev, err)
		}
		if got := status(); got == nil || !strings.HasSuffix(strings.Join(got.Argv, " "), " --phase test") {
			t.Fatalf("post-settlement status: %+v", got)
		}
		out, err = run(append(append([]string{}, next.Argv[1:]...), "--json", "--progress=false")...)
		var tested struct{ Result workflow.WorkResult }
		if err != nil || json.Unmarshal([]byte(out), &tested) != nil || !tested.Result.ValidationPassed || tested.Result.PhaseCompleted != "test" ||
			tested.Result.Validation == nil || len(tested.Result.Validation.CheckOutcomes) != 1 || !tested.Result.Validation.CheckOutcomes[0].Passed ||
			runner.developers != 2 || runner.testers != 2 {
			t.Fatalf("independent validation: %v %s (%d developer, %d tester)", err, out, runner.developers, runner.testers)
		}
		if got := status(); got == nil || got.Reason != "ready_to_submit" {
			t.Fatalf("validated candidate status: %+v", got)
		}
	})
}
