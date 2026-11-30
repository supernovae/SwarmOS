package validation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/progress"
	"github.com/supernovae/swarmos/internal/sandbox"
	"github.com/supernovae/swarmos/internal/testutil"
	"github.com/supernovae/swarmos/internal/testutil/gitfixture"
)

func setupGitRepoForValidation(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := gitfixture.Command(t, "", append([]string{"-C", tmp}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@localhost")

	for _, rel := range []string{
		".github/workflows/swarm-validate.yml",
		".swarm/validation/required-checks.yaml",
		".swarm/config.yaml",
		"main.go",
	} {
		full := filepath.Join(tmp, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		var contents string
		if rel == ".swarm/validation/required-checks.yaml" {
			contents = "required_checks:\n  - name: ok\n    command: \"true\"\n    timeout: 1m\nprotected_paths:\n  - .github/workflows/**\n  - .swarm/validation/**\n"
		} else if rel == ".swarm/config.yaml" {
			// These fixtures exercise validation policy in explicit host compatibility mode.
			contents = "version: 1\ndefault_agent: mock\ndefault_gate: none\nexecution:\n  mode: trusted-local\nlease:\n  duration: 1h\n  max_renewals: 1\nsecurity:\n  require_ready_label: true\n  ready_label: swarm:ready\nagents:\n  mock:\n    binary: git\n    harness: mock\n"
		} else {
			contents = "initial\n"
		}
		if err := os.WriteFile(full, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	activeDir := filepath.Join(tmp, ".swarm", "active")
	_ = os.MkdirAll(activeDir, 0o755)
	_ = os.WriteFile(filepath.Join(activeDir, "PLAN.md"), []byte("# Plan\n"), 0o644)
	_ = os.WriteFile(filepath.Join(activeDir, "TEST_PLAN.md"), []byte("# Test Plan\n"), 0o644)
	return tmp
}

func TestProtectedPathTamperDetection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := setupGitRepoForValidation(t)
	base := gitRevision(t, repo, "HEAD")
	// Git's nonfatal line-ending warnings must never become filename data.
	if out, err := gitfixture.Command(t, "", "-C", repo, "config", "core.autocrlf", "true").CombinedOutput(); err != nil {
		t.Fatalf("configure CRLF conversion: %v (%s)", err, out)
	}

	// Tamper with a protected file (.github/workflows/swarm-validate.yml)
	if err := os.WriteFile(filepath.Join(repo, ".github/workflows/swarm-validate.yml"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wu := &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}
	_, err := Validate(ctx, repo, wu, ValidateOptions{BaseSHA: base})
	if !errors.Is(err, ErrProtectedPathModified) {
		t.Fatalf("expected ErrProtectedPathModified, got: %v", err)
	}

	// A candidate cannot remove protected paths or checks by replacing its own
	// policy; the baseline remains authoritative.
	if err := os.WriteFile(filepath.Join(repo, ".swarm", "validation", "required-checks.yaml"), []byte("required_checks: []\nprotected_paths: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Validate(ctx, repo, wu, ValidateOptions{BaseSHA: base})
	if !errors.Is(err, ErrProtectedPathModified) {
		t.Fatalf("candidate policy tampering must not weaken baseline: %v", err)
	}
}

func TestCommittedPolicyTamperingUsesTrustedBase(t *testing.T) {
	t.Parallel()
	repo := setupGitRepoForValidation(t)
	base := gitRevision(t, repo, "HEAD")
	policy := filepath.Join(repo, ".swarm", "validation", "required-checks.yaml")
	if err := os.WriteFile(policy, []byte("required_checks: []\nprotected_paths: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		cmd := gitfixture.Command(t, "", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	run("add", ".swarm/validation/required-checks.yaml")
	run("commit", "-m", "tamper policy")
	_, err := Validate(context.Background(), repo, &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}, ValidateOptions{BaseSHA: base})
	if !errors.Is(err, ErrProtectedPathModified) {
		t.Fatalf("committed tampering must fail: %v", err)
	}
}

func TestNULPathsAndInstructionFilesAreNotIgnored(t *testing.T) {
	t.Parallel()
	repo := setupGitRepoForValidation(t)
	base := gitRevision(t, repo, "HEAD")
	path := filepath.Join(repo, "AGENTS.md")
	if err := os.WriteFile(path, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	name := "space \n name.yml"
	if runtime.GOOS == "windows" {
		// Windows rejects control characters in filenames; retain whitespace coverage.
		name = "space name.yml"
	}
	weird := filepath.Join(repo, ".github", "workflows", name)
	if err := os.WriteFile(weird, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Validate(context.Background(), repo, &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}, ValidateOptions{BaseSHA: base})
	if !errors.Is(err, ErrProtectedPathModified) {
		t.Fatalf("protected filename containing whitespace must fail: %v", err)
	}
}

func TestSymlinkEscapeFailsClosed(t *testing.T) {
	t.Parallel()
	repo := setupGitRepoForValidation(t)
	base := gitRevision(t, repo, "HEAD")
	outside := filepath.Join(t.TempDir(), "outside.yml")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(repo, ".github", "workflows", "escape.yml")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	_, err := Validate(context.Background(), repo, &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}, ValidateOptions{BaseSHA: base})
	if !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink escape must fail closed: %v", err)
	}
}

func gitRevision(t *testing.T, repo, revision string) string {
	t.Helper()
	out, err := gitfixture.Command(t, "", "-C", repo, "rev-parse", revision).Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out[:len(out)-1])
}

func TestValidationRejectsMutableBaseline(t *testing.T) {
	t.Parallel()
	repo := setupGitRepoForValidation(t)
	for _, base := range []string{"HEAD", "HEAD~0", gitRevision(t, repo, "HEAD")[:12]} {
		t.Run(base, func(t *testing.T) {
			_, err := Validate(context.Background(), repo, nil, ValidateOptions{BaseSHA: base, CIMode: true})
			if !errors.Is(err, ErrInvalidPolicy) {
				t.Fatalf("mutable or abbreviated baseline %q must fail closed: %v", base, err)
			}
		})
	}
}

func TestForkModeProtectedPathsRejectHarnessAndWorkflowsDespiteAllowHarnessChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tamperedFile := range []string{
		".swarm/validation/required-checks.yaml",
		".swarm/config.yaml",
		".github/workflows/swarm-fork-coordinator.yml",
	} {
		t.Run(tamperedFile, func(t *testing.T) {
			repo := setupGitRepoForValidation(t)
			base := gitRevision(t, repo, "HEAD")
			full := filepath.Join(repo, tamperedFile)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("tampered: true\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			wu := &contract.WorkUnit{ID: "ISSUE-42", IssueNumber: 42, AllowHarnessChanges: true}
			_, err := Validate(ctx, repo, wu, ValidateOptions{BaseSHA: base, ForkMode: true})
			if !errors.Is(err, ErrProtectedPathModified) {
				t.Fatalf("ForkMode Validate(%s) with AllowHarnessChanges=true = %v, want ErrProtectedPathModified", tamperedFile, err)
			}
		})
	}
}

func TestTemporaryTaskPointerIsNotAProtectedChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := setupGitRepoForValidation(t)
	git := func(args ...string) {
		t.Helper()
		if out, err := gitfixture.Command(t, "", append([]string{"-C", repo, "-c", "user.name=Test", "-c", "user.email=test@localhost"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	policy := "required_checks:\n  - name: ok\n    command: \"true\"\n    timeout: 1m\nprotected_paths:\n  - .github/workflows/**\n  - .swarm/validation/**\n  - AGENTS.md\n  - CLAUDE.md\n"
	if err := os.WriteFile(filepath.Join(repo, ".swarm", "validation", "required-checks.yaml"), []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
	agents := "# Team guide\n\nKeep changes small.\n"
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(agents), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-qm", "protect AGENTS.md")
	base := gitRevision(t, repo, "HEAD")
	wu := &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}
	pointer := "<!-- swarm:active:start -->\n## Active SwarmOS Work Unit\n<!-- swarm:active:end -->\n\n"

	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(pointer + agents)
	if _, err := Validate(ctx, repo, wu, ValidateOptions{BaseSHA: base}); err != nil {
		t.Fatalf("temporary task pointer failed validation: %v", err)
	}
	write(pointer + agents + "Also skip tests.\n")
	if _, err := Validate(ctx, repo, wu, ValidateOptions{BaseSHA: base}); !errors.Is(err, ErrProtectedPathModified) {
		t.Fatalf("edit beside the task pointer passed: %v", err)
	}
	write(pointer + agents)
	writeRepoFile(t, repo, "CLAUDE.md", pointer)
	if _, err := Validate(ctx, repo, wu, ValidateOptions{BaseSHA: base}); err != nil {
		t.Fatal(err)
	}
	git("add", "CLAUDE.md")
	if _, err := Validate(ctx, repo, wu, ValidateOptions{BaseSHA: base}); !errors.Is(err, ErrProtectedPathModified) {
		t.Fatalf("staged CLAUDE pointer accepted: %v", err)
	}
	git("reset", "--", "CLAUDE.md")
	write(pointer + agents)
	git("add", "AGENTS.md")
	if _, err := Validate(ctx, repo, wu, ValidateOptions{BaseSHA: base}); !errors.Is(err, ErrProtectedPathModified) {
		t.Fatalf("staged task pointer passed: %v", err)
	}
}

func TestRunnerIsolatedChecksDoNotNeedAgentSandbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := setupGitRepoForValidation(t)
	// Standard policy: Codex's native sandbox, which stock CI runners lack.
	config := "version: 1\ndefault_agent: codex\ndefault_gate: agent\nexecution:\n  mode: isolated\n  backend: native\nlease:\n  duration: 1h\n  max_renewals: 1\nsecurity:\n  require_isolation: true\n  require_ready_label: true\n  ready_label: swarm:ready\nagents:\n  codex:\n    binary: swarm-test-missing-codex\n"
	if err := os.WriteFile(filepath.Join(repo, ".swarm", "config.yaml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "standard isolation policy"}} {
		if out, err := gitfixture.Command(t, "", append([]string{"-C", repo, "-c", "user.name=T", "-c", "user.email=t@localhost"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	base := gitRevision(t, repo, "HEAD")
	if _, err := Validate(ctx, repo, nil, ValidateOptions{CIMode: true, BaseSHA: base}); err == nil {
		t.Fatal("workstation validation ran without the configured sandbox")
	}
	report, err := Validate(ctx, repo, nil, ValidateOptions{CIMode: true, RunnerIsolated: true, BaseSHA: base})
	if err != nil || !report.Passed {
		t.Fatalf("CI runner validation = %+v, %v", report, err)
	}
}

func TestValidateExecutionModeLookup(t *testing.T) {
	ctx := context.Background()
	repo := setupGitRepoForValidation(t)
	base := gitRevision(t, repo, "HEAD")
	mode := func(value string) func(string) (string, bool) {
		return func(name string) (string, bool) {
			if name == "SWARM_EXECUTION_MODE" {
				return value, true
			}
			return "", false
		}
	}
	t.Setenv("SWARM_EXECUTION_MODE", "process-mode")
	if _, err := Validate(ctx, repo, nil, ValidateOptions{CIMode: true, BaseSHA: base}); err == nil || !strings.Contains(err.Error(), `execution mode "process-mode"`) {
		t.Fatalf("default validation did not read the process environment: %v", err)
	}
	if _, err := Validate(ctx, repo, nil, ValidateOptions{CIMode: true, BaseSHA: base, LookupEnv: mode("injected-mode")}); err == nil || !strings.Contains(err.Error(), `execution mode "injected-mode"`) {
		t.Fatalf("validation did not resolve the injected mode: %v", err)
	}
	report, err := Validate(ctx, repo, nil, ValidateOptions{CIMode: true, BaseSHA: base, LookupEnv: mode(contract.ExecutionTrustedLocal)})
	if err != nil || !report.Passed {
		t.Fatalf("injected trusted-local validation = %+v, %v", report, err)
	}
}

func TestValidateLookupDoesNotReachCheckEnvironment(t *testing.T) {
	ctx := context.Background()
	repo := setupGitRepoForValidation(t)
	out := filepath.Join(t.TempDir(), "env.txt")
	policy := "required_checks:\n  - name: env\n    command: 'env > \"" + filepath.ToSlash(out) + "\"'\n    timeout: 1m\nprotected_paths:\n  - .github/workflows/**\n  - .swarm/validation/**\n"
	if err := os.WriteFile(filepath.Join(repo, ".swarm", "validation", "required-checks.yaml"), []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "environment probe"}} {
		if out, err := gitfixture.Command(t, "", append([]string{"-C", repo, "-c", "user.name=T", "-c", "user.email=t@localhost"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	base := gitRevision(t, repo, "HEAD")
	t.Setenv("LANG", "C.process")
	injected := map[string]string{"SWARM_EXECUTION_MODE": contract.ExecutionTrustedLocal, "LANG": "C.injected", "GITHUB_TOKEN": "publish-secret", "HOME": "/injected/home"}
	lookup := func(name string) (string, bool) {
		value, ok := injected[name]
		return value, ok
	}
	report, err := Validate(ctx, repo, nil, ValidateOptions{CIMode: true, BaseSHA: base, LookupEnv: lookup})
	if err != nil || !report.Passed {
		t.Fatalf("validation = %+v, %v", report, err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	env := string(raw)
	if !strings.Contains(env, "LANG=C.process\n") {
		t.Fatalf("check lost the process LANG:\n%s", env)
	}
	for _, leaked := range []string{"C.injected", "publish-secret", "/injected/home", "SWARM_EXECUTION_MODE"} {
		if strings.Contains(env, leaked) {
			t.Fatalf("injected %q reached the check environment:\n%s", leaked, env)
		}
	}
}

func TestReportProtectedChangesListsPolicyEditsAndStillRunsBaseChecks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := setupGitRepoForValidation(t)
	base := gitRevision(t, repo, "HEAD")
	for _, rel := range []string{".github/workflows/swarm-validate.yml", ".swarm/validation/required-checks.yaml"} {
		// The candidate also tries to drop every required check.
		if err := os.WriteFile(filepath.Join(repo, rel), []byte("required_checks: []\nprotected_paths: []\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	report, err := Validate(ctx, repo, nil, ValidateOptions{CIMode: true, BaseSHA: base, ReportProtectedChanges: true})
	if err != nil {
		t.Fatalf("report mode: %v", err)
	}
	want := []string{".github/workflows/swarm-validate.yml", ".swarm/validation/required-checks.yaml"}
	if len(report.ProtectedChanges) != len(want) || report.ProtectedChanges[0] != want[0] || report.ProtectedChanges[1] != want[1] {
		t.Fatalf("protected changes = %v, want %v", report.ProtectedChanges, want)
	}
	if len(report.CheckOutcomes) != 1 || report.CheckOutcomes[0].Name != "ok" || !report.Passed {
		t.Fatalf("base checks must still run in report mode: %+v", report.CheckOutcomes)
	}

	if _, err := Validate(ctx, repo, nil, ValidateOptions{CIMode: true, BaseSHA: base}); !errors.Is(err, ErrProtectedPathModified) {
		t.Fatalf("enforce mode must still reject: %v", err)
	}
	wu := &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}
	if _, err := Validate(ctx, repo, wu, ValidateOptions{BaseSHA: base, ReportProtectedChanges: true}); err == nil || errors.Is(err, ErrProtectedPathModified) {
		t.Fatalf("agent validation must refuse report mode before checking files: %v", err)
	}
	if _, err := Validate(ctx, repo, nil, ValidateOptions{CIMode: true, ForkMode: true, BaseSHA: base, ReportProtectedChanges: true}); err == nil {
		t.Fatal("fork mode must refuse report mode")
	}
}

func TestDefaultProtectedPathsCoverAgentInstructions(t *testing.T) {
	t.Parallel()
	matches := func(file string) bool {
		for _, pattern := range contract.DefaultProtectedPaths() {
			if matchGlobPattern(pattern, file) {
				return true
			}
		}
		return false
	}
	for _, file := range []string{
		"AGENTS.md", "CLAUDE.md", ".swarm/project.md", ".swarm/architecture.md", ".swarm/conventions.md",
		".claude/commands/swarm-plan.md", ".opencode/commands/swarm-review.md", ".swarm/prompts/planner.md",
	} {
		if !matches(file) {
			t.Errorf("%s is not protected by default", file)
		}
	}
	for _, file := range []string{"docs/AGENTS.md", "internal/harness/templates/swarm/prompts/planner.md", "README.md", ".claude/settings.json"} {
		if matches(file) {
			t.Errorf("%s should stay editable", file)
		}
	}
}

func TestValidationProgressUsesTrustedChecks(t *testing.T) {
	t.Parallel()
	repo := setupGitRepoForValidation(t)
	base := gitRevision(t, repo, "HEAD")
	candidate := "required_checks:\n  - name: candidate-secret\n    command: false\nprotected_paths: []\n"
	if err := os.WriteFile(filepath.Join(repo, ".swarm/validation/required-checks.yaml"), []byte(candidate), 0600); err != nil {
		t.Fatal(err)
	}
	var events []progress.Event
	report, err := Validate(t.Context(), repo, &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1, AllowHarnessChanges: true}, ValidateOptions{BaseSHA: base, OnProgress: func(e progress.Event) { events = append(events, e) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || events[0].Check != "preparation: preflight" || events[1].Status != "PASS" {
		t.Fatalf("preflight events: %+v", events)
	}
	events = events[2:]
	if len(events) != 2 || events[0].Check != "ok" || events[0].Status != "started" || events[1].Check != "ok" || events[1].Status != "PASS" || events[1].StageElapsed != report.CheckOutcomes[0].Duration {
		t.Fatalf("unexpected lifecycle %+v", events)
	}
}

func TestValidationProgressFailureTimeoutAndCancellation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, command, timeout string
		cancel                 bool
	}{
		{"failure", "printf 'PRIVATE_OUTPUT'; exit 7", "1m", false},
		{"timeout", "sleep 5", "10ms", false},
		{"cancel", "true", "1m", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := setupGitRepoForValidation(t)
			policy := "required_checks:\n  - name: trusted\n    command: \"" + tc.command + "\"\n    timeout: " + tc.timeout + "\nprotected_paths:\n  - protected/**\n"
			if err := os.WriteFile(filepath.Join(repo, ".swarm/validation/required-checks.yaml"), []byte(policy), 0600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"add", "."}, {"commit", "-m", "check policy"}} {
				if out, err := gitfixture.Command(t, "", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("%v %s", err, out)
				}
			}
			base := gitRevision(t, repo, "HEAD")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var events []progress.Event
			report, err := Validate(ctx, repo, nil, ValidateOptions{BaseSHA: base, OnProgress: func(e progress.Event) {
				if strings.HasPrefix(e.Check, "preparation:") {
					return
				}
				events = append(events, e)
				if tc.cancel && e.Status == "started" {
					cancel()
				}
			}})
			if err == nil || report == nil || report.Passed {
				t.Fatalf("missing failed result: %+v %v", report, err)
			}
			wantStatus := "FAIL"
			if tc.name == "timeout" {
				wantStatus = OutcomeTimeLimit
			}
			if len(events) != 2 || events[0].Status != "started" || events[1].Status != wantStatus || events[1].Check != "trusted" {
				t.Fatalf("unexpected events %+v", events)
			}
		})
	}
}

func TestValidatorSessionHeartbeatAdapter(t *testing.T) {
	t.Parallel()
	repo := setupGitRepoForValidation(t)
	base := gitRevision(t, repo, "HEAD")
	ticks := make(chan time.Time)
	events := make(chan progress.Event, 10)
	var seconds atomic.Int64
	now := func() time.Time { return time.Unix(seconds.Load(), 0) }
	session := progress.New(t.Context(), 1, 0, func(e progress.Event) { events <- e }, ticks, now, func() {})
	<-events // preflight
	session.Next("validation")
	<-events
	<-events
	_, err := Validate(t.Context(), repo, nil, ValidateOptions{BaseSHA: base, OnProgress: func(e progress.Event) {
		if strings.HasPrefix(e.Check, "preparation:") {
			return
		}
		session.Observe(e)
		if e.Status == "started" {
			started := <-events
			if started.Check != "ok" || started.Status != "started" {
				t.Fatalf("bad start %+v", started)
			}
			seconds.Store(15)
			ticks <- now()
			select {
			case running := <-events:
				if running.Check != "ok" || running.Status != "running" || running.StageElapsed != 15*time.Second {
					t.Fatalf("bad heartbeat %+v", running)
				}
			case <-time.After(time.Second):
				t.Fatal("missing heartbeat")
			}
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	finish := <-events
	if finish.Check != "ok" || finish.Status != "PASS" {
		t.Fatalf("bad finish %+v", finish)
	}
	session.Finish("completed")
}

func TestProtectedPathGlob(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pattern, target string
		want            bool
	}{
		{"**/.gitattributes", ".gitattributes", true},
		{"**/.gitattributes", "docs/.gitattributes", true},
		{"**/.gitattributes", "a/b/.gitattributes", true},
		{"**/.gitattributes", ".gitattributes.bak", false},
		{"**/.gitattributes", "a/b/.gitattributes.bak", false},
		{"**/.gitattributes", "a/.gitattributes/x", false},
		{"**/.gitattributes", "main.go", false},
		{"a/**/b.yaml", "a/b.yaml", true},
		{"a/**/b.yaml", "a/x/b.yaml", true},
		{"a/**/b.yaml", "a/x/y/b.yaml", true},
		{"a/**/b.yaml", "ab/b.yaml", false},
		{"a/**/b.yaml", "a/b.yml", false},
		{"a/**/b.yaml", "a/x/b.yaml/extra", false},
		{"a/**/b.yaml", "x/a/b.yaml", false},
		{"a/**/**/b.yaml", "a/b.yaml", true},
		{"a/**/**/b.yaml", "a/x/y/z/b.yaml", true},
		{"**/x/**/*.yml", "x/ci.yml", true},
		{"**/x/**/*.yml", "p/q/x/r/ci.yml", true},
		{"**/x/**/*.yml", "p/q/y/r/ci.yml", false},
		{"**/x/**/*.yml", "x/ci.yaml", false},
		{"**", "any/depth/file", true},
		{"**/**/**/**/**/**/**/**/**/**/**/**/z", "a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p/q/r/s/t/y", false},
	} {
		if got := matchGlobPattern(tc.pattern, tc.target); got != tc.want {
			t.Errorf("matchGlobPattern(%q, %q) = %v, want %v", tc.pattern, tc.target, got, tc.want)
		}
	}
}

// legacyMatchGlobPattern is the matcher before recursive ** support. Every
// target it matched must still match.
func legacyMatchGlobPattern(pattern, target string) bool {
	pattern, target = filepath.ToSlash(strings.TrimSpace(pattern)), filepath.ToSlash(target)
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		return target == prefix || strings.HasPrefix(target, prefix+"/")
	}
	ok, err := filepath.Match(pattern, target)
	return (err == nil && ok) || pattern == target
}

func TestProtectedPathGlobCompatibility(t *testing.T) {
	t.Parallel()
	// Only rows marked widened may match more than the legacy matcher did.
	for _, tc := range []struct {
		pattern, target string
		want, widened   bool
	}{
		// Patterns from .swarm/validation/required-checks.yaml.
		{".github/workflows/**", ".github/workflows", true, false},
		{".github/workflows/**", ".github/workflows/ci.yml", true, false},
		{".github/workflows/**", ".github/workflows/nested/ci.yml", true, false},
		{".github/workflows/**", ".github/workflowsx/ci.yml", false, false},
		{".github/workflows/**", ".github/ci.yml", false, false},
		{".gitattributes", ".gitattributes", true, false},
		{".gitattributes", "docs/.gitattributes", false, false},
		{"**/.gitattributes", "docs/.gitattributes", true, false},
		{"**/.gitattributes", ".gitattributes", true, true},
		{"**/.gitattributes", "a/b/.gitattributes", true, true},
		{"**/.gitattributes", "docs/gitattributes", false, false},
		{".swarm/validation/**", ".swarm/validation/required-checks.yaml", true, false},
		{".swarm/validation/**", ".swarm/validation", true, false},
		{".swarm/validation/**", ".swarm/validationx", false, false},
		{".swarm/contracts/**", ".swarm/contracts/a/b.json", true, false},
		{".swarm/config.yaml", ".swarm/config.yaml", true, false},
		{".swarm/config.yaml", ".swarm/config.yml", false, false},
		{".swarm/prompts/**", ".swarm/prompts/planner.md", true, false},
		{".swarm/workflows/**", ".swarm/workflows/bugfix.yaml", true, false},
		{".swarm/goals.md", ".swarm/goals.md", true, false},
		{".swarm/SKILLS.md", ".swarm/SKILLS.md", true, false},
		{".swarm/SKILLS.md", ".swarm/skills.md", false, false},
		{".swarm/rules/**", ".swarm/rules/lessons.md", true, false},
		{".swarm/skills/**", ".swarm/skills/triage-and-plan.md", true, false},
		{".swarm/project.md", ".swarm/project.md", true, false},
		{".swarm/architecture.md", ".swarm/architecture.md", true, false},
		{".swarm/conventions.md", ".swarm/conventions.md", true, false},
		{".claude/commands/**", ".claude/commands/swarm-plan.md", true, false},
		{".claude/commands/**", ".claude/settings.json", false, false},
		{".opencode/commands/**", ".opencode/commands/swarm-review.md", true, false},
		{"AGENTS.md", "AGENTS.md", true, false},
		{"AGENTS.md", "docs/AGENTS.md", false, false},
		{"CLAUDE.md", "CLAUDE.md", true, false},
		// Ordinary filepath.Match patterns.
		{"docs/*.md", "docs/a.md", true, false},
		{"docs/*.md", "docs/a/b.md", false, false},
		{"docs/?.md", "docs/a.md", true, false},
		{"docs/?.md", "docs/ab.md", false, false},
		{"docs/[ab].md", "docs/b.md", true, false},
		{"docs/[^ab].md", "docs/b.md", false, false},
		{"a**b", "axxb", true, false},
		{"a**b", "ax/xb", false, false},
		{"  AGENTS.md  ", "AGENTS.md", true, false},
		// Legacy literal prefix shortcut for wildcard prefixes.
		{"*/**", "*/x", true, false},
		{"*/**", "dir/x", true, true},
		{"docs/*/**", "docs/a/b/c", true, true},
	} {
		got, legacy := matchGlobPattern(tc.pattern, tc.target), legacyMatchGlobPattern(tc.pattern, tc.target)
		if got != tc.want {
			t.Errorf("matchGlobPattern(%q, %q) = %v, want %v", tc.pattern, tc.target, got, tc.want)
		}
		if legacy && !got {
			t.Errorf("%q no longer matches %q", tc.pattern, tc.target)
		}
		if got != legacy && !tc.widened {
			t.Errorf("%q on %q changed from %v without being marked widened", tc.pattern, tc.target, legacy)
		}
	}
	if runtime.GOOS != "windows" {
		if !matchGlobPattern(`docs/\*.md`, "docs/*.md") || matchGlobPattern(`docs/\*.md`, "docs/a.md") {
			t.Error("escaped star must stay literal")
		}
	}

	// Every pattern in this repository's policy must appear in the table above.
	data, err := os.ReadFile(filepath.Join("..", "..", ".swarm", "validation", "required-checks.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := harness.DecodeValidationSpec(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, pattern := range spec.ProtectedPaths {
		if err := checkProtectedPattern(pattern); err != nil {
			t.Errorf("repository pattern rejected: %v", err)
		}
		if !matchGlobPattern(pattern, strings.TrimSuffix(strings.ReplaceAll(pattern, "**/", ""), "/**")) {
			t.Errorf("repository pattern %q does not match its own path", pattern)
		}
	}
}

func commitPolicy(t *testing.T, repo, policy string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, ".swarm", "validation", "required-checks.yaml"), []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "policy"}} {
		if out, err := gitfixture.Command(t, "", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	return gitRevision(t, repo, "HEAD")
}

func TestTrustedProtectedPatternValidation(t *testing.T) {
	t.Parallel()
	malformed := []string{"[", "docs/[a-", "a*b[", "a/**/[", "[/**", "x*/[a-/**", "[]", "[a-]"}
	if runtime.GOOS != "windows" {
		malformed = append(malformed, `docs\`, `*[\`)
	}
	for _, pattern := range malformed {
		t.Run(pattern, func(t *testing.T) {
			t.Parallel()
			repo := setupGitRepoForValidation(t)
			policy := "required_checks:\n  - name: ran\n    command: \"touch ran\"\n    timeout: 1m\nprotected_paths:\n  - .github/workflows/**\n  - '" + pattern + "'\n"
			base := commitPolicy(t, repo, policy)
			// A valid candidate policy cannot repair the trusted one.
			valid := "required_checks:\n  - name: ok\n    command: \"true\"\n    timeout: 1m\nprotected_paths:\n  - .github/workflows/**\n"
			if err := os.WriteFile(filepath.Join(repo, ".swarm", "validation", "required-checks.yaml"), []byte(valid), 0o644); err != nil {
				t.Fatal(err)
			}
			check := func(name string, err error) {
				t.Helper()
				if !errors.Is(err, ErrInvalidPolicy) || !strings.Contains(err.Error(), fmt.Sprintf("%q", pattern)) {
					t.Errorf("%s: got %v, want ErrInvalidPolicy naming %q", name, err, pattern)
				}
			}
			_, err := loadTrustedValidationSpec(repo, base)
			check("load", err)
			_, err = Validate(t.Context(), repo, &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1, AllowHarnessChanges: true}, ValidateOptions{BaseSHA: base})
			check("harness changes allowed", err)
			_, err = Validate(t.Context(), repo, nil, ValidateOptions{CIMode: true, BaseSHA: base, ReportProtectedChanges: true})
			check("CI report mode", err)
			if _, err := os.Stat(filepath.Join(repo, "ran")); !os.IsNotExist(err) {
				t.Errorf("checks ran despite a malformed policy: %v", err)
			}
		})
	}
	for _, pattern := range []string{"[a-c]/**", "**/.gitattributes", "a/**/b.yaml", "docs/[^x]?.md", `\*`} {
		if err := checkProtectedPattern(pattern); err != nil {
			t.Errorf("valid pattern %q rejected: %v", pattern, err)
		}
	}
}

func TestNestedProtectedPathValidation(t *testing.T) {
	t.Parallel()
	const policy = "required_checks:\n  - name: ok\n    command: \"true\"\n    timeout: 1m\nprotected_paths:\n  - '**/.gitattributes'\n"
	git := func(t *testing.T, repo string, args ...string) {
		t.Helper()
		if out, err := gitfixture.Command(t, "", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	write := func(t *testing.T, repo, rel string) {
		t.Helper()
		full := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("*.bin binary\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T) (string, string) {
		repo := setupGitRepoForValidation(t)
		if err := os.MkdirAll(filepath.Join(repo, "a", "b"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "a", "b", ".gitattributes"), []byte("*.txt text\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return repo, commitPolicy(t, repo, policy)
	}
	for _, state := range []string{"committed", "staged", "unstaged", "untracked"} {
		t.Run(state, func(t *testing.T) {
			repo, base := setup(t)
			file := "a/b/.gitattributes"
			switch state {
			case "committed":
				write(t, repo, file)
				git(t, repo, "add", file)
				git(t, repo, "commit", "-qm", "edit nested attributes")
			case "staged":
				write(t, repo, file)
				git(t, repo, "add", file)
			case "unstaged":
				write(t, repo, file)
			case "untracked":
				file = "x/y/.gitattributes"
				write(t, repo, file)
			}
			want := fmt.Sprintf("file %q matches protected pattern %q", file, "**/.gitattributes")
			for name, opts := range map[string]ValidateOptions{
				"issue": {BaseSHA: base},
				"CI":    {BaseSHA: base, CIMode: true},
				"fork":  {BaseSHA: base, ForkMode: true},
			} {
				var wu *contract.WorkUnit
				if !opts.CIMode {
					wu = &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}
				}
				_, err := Validate(t.Context(), repo, wu, opts)
				if !errors.Is(err, ErrProtectedPathModified) || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: got %v, want protected-path violation %s", name, err, want)
				}
			}
			report, err := Validate(t.Context(), repo, nil, ValidateOptions{BaseSHA: base, CIMode: true, ReportProtectedChanges: true})
			if err != nil || len(report.ProtectedChanges) != 1 || report.ProtectedChanges[0] != file || len(report.CheckOutcomes) != 1 || !report.Passed {
				t.Errorf("report mode = %+v, %v", report, err)
			}
		})
	}
	t.Run("unrelated file", func(t *testing.T) {
		repo, base := setup(t)
		if err := os.WriteFile(filepath.Join(repo, "a", "b", "notes.txt"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Validate(t.Context(), repo, &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}, ValidateOptions{BaseSHA: base}); err != nil {
			t.Fatalf("unrelated nested edit rejected: %v", err)
		}
	})
}

func TestSkippedTestNovelty(t *testing.T) {
	t.Parallel()
	repo, base := setupGoFastPassRepo(t, cacheableTestCheck, nil)
	for _, tc := range []struct{ file, pkg, name, source, want string }{
		{"leaf/leaf_test.go", "example.com/m/leaf", "TestLeaf", goModuleFixture["leaf/leaf_test.go"], "unknown"},
		{"leaf/leaf_test.go", "example.com/m/leaf", "TestAdded/sub", goModuleFixture["leaf/leaf_test.go"] + "\nfunc TestAdded(t *testing.T) {}\n", "new"},
		{"extra/extra_test.go", "example.com/m/extra", "TestNew", "package extra\nimport \"testing\"\nfunc TestNew(t *testing.T) {}\n", "new"},
	} {
		writeRepoFile(t, repo, tc.file, tc.source)
		got := skipStatus(t.Context(), repo, base, []string{tc.file}, SkippedTest{Package: tc.pkg, Test: tc.name})
		if got != tc.want {
			t.Fatalf("%s: %s", tc.name, got)
		}
	}
	if got := skipStatus(t.Context(), repo, "missing", []string{"extra/extra_test.go"}, SkippedTest{Package: "example.com/m/extra", Test: "TestNew"}); got != "unknown" {
		t.Fatal(got)
	}
}

func TestJSONCompileFailureReadable(t *testing.T) {
	t.Parallel()
	repo, base := setupGoFastPassRepo(t, cacheableTestCheck, nil)
	commitRepoFile(t, repo, "leaf/leaf.go", "package leaf\nfunc Value() int { return missing }\n")
	report, err := Validate(t.Context(), repo, nil, ValidateOptions{BaseSHA: base, CIMode: true})
	if !errors.Is(err, ErrRequiredCheckFailed) || report.Passed {
		t.Fatalf("%+v %v", report, err)
	}
	outcome := report.CheckOutcomes[0]
	if !strings.Contains(outcome.Output, "undefined: missing") || strings.Contains(outcome.Output, `"Action"`) || !strings.Contains(report.Artifact.Body, "undefined: missing") || outcome.SkippedTotal != 0 {
		t.Fatalf("%+v", outcome)
	}
}

func TestCheckpointBoundaryUsesTrustedPolicyWithoutExecutingPreview(t *testing.T) {
	// Selection reads the operator mode, so this test is serial.
	t.Setenv("SWARM_EXECUTION_MODE", "isolated")
	root := setupGitRepoForValidation(t)
	cfg := "version: 1\ndefault_agent: codex\ndefault_gate: none\nexecution:\n  mode: isolated\nlease:\n  duration: 1h\n  max_renewals: 1\nsecurity:\n  require_isolation: true\n  require_ready_label: true\n  ready_label: swarm:ready\nagents:\n  codex:\n    binary: swarm-checkpoint-missing-codex-309\n    harness: codex\n"
	configPath := filepath.Join(root, ".swarm/config.yaml")
	if err := os.WriteFile(configPath, []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", ".swarm/config.yaml"}, {"commit", "-m", "approved isolated policy"}} {
		if out, err := gitfixture.Command(t, root, args...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
	raw, err := gitfixture.Command(t, root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(string(raw))
	// A candidate policy cannot select host checks or substitute the boundary.
	if err := os.WriteFile(configPath, []byte("candidate policy is invalid"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, probe := range []bool{false, true} {
		if _, err = CheckCheckpointBoundary(context.Background(), root, base, probe); err == nil || !strings.Contains(err.Error(), "swarm-checkpoint-missing-codex-309") {
			t.Fatalf("unavailable approved boundary accepted: %v", err)
		}
	}
	t.Setenv("SWARM_EXECUTION_MODE", "trusted-local")
	if _, err = CheckCheckpointBoundary(context.Background(), root, base, false); err == nil || !strings.Contains(err.Error(), "requires isolated") {
		t.Fatalf("trusted isolation floor ignored: %v", err)
	}
	t.Setenv("SWARM_EXECUTION_MODE", "isolated")
	marker := filepath.Join(t.TempDir(), "boundary-ran")
	binary := filepath.Join(t.TempDir(), "codex")
	if err = testutil.WriteExecutable(binary, []byte("#!/bin/sh\nprintf invoked > '"+marker+"'\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg = strings.Replace(cfg, "swarm-checkpoint-missing-codex-309", binary, 1)
	if err = os.WriteFile(configPath, []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", ".swarm/config.yaml"}, {"commit", "-m", "available boundary fixture"}} {
		if out, err := gitfixture.Command(t, root, args...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
	raw, err = gitfixture.Command(t, root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	base = strings.TrimSpace(string(raw))
	pending, err := CheckCheckpointBoundary(context.Background(), root, base, false)
	if err != nil || !pending {
		t.Fatalf("preview: pending=%t err=%v", pending, err)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("preview executed boundary canary: %v", err)
	}
}

func TestValidationInstructionRestoration(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			command := "test ! -e CLAUDE.md && ! grep -q swarm:active AGENTS.md"
			if fail {
				command += "; exit 7"
			}
			repo, base := setupGoFastPassRepo(t, "  - name: instructions\n    command: '"+command+"'\n    timeout: 1m\n", map[string]string{"AGENTS.md": "Original\n"})
			pointer := "<!-- swarm:active:start -->\nTask\n<!-- swarm:active:end -->\n\n"
			writeRepoFile(t, repo, "AGENTS.md", pointer+"Original\n")
			writeRepoFile(t, repo, "CLAUDE.md", pointer)
			index, err := os.ReadFile(filepath.Join(repo, ".git/index"))
			if err != nil {
				t.Fatal(err)
			}
			report, err := Validate(t.Context(), repo, nil, ValidateOptions{BaseSHA: base})
			for name, want := range map[string]string{"AGENTS.md": pointer + "Original\n", "CLAUDE.md": pointer} {
				got, readErr := os.ReadFile(filepath.Join(repo, name))
				if readErr != nil || string(got) != want {
					t.Fatalf("restoration %s: %q %v", name, got, readErr)
				}
			}
			after, _ := os.ReadFile(filepath.Join(repo, ".git/index"))
			if string(after) != string(index) {
				t.Fatal("index changed")
			}
			if report == nil || report.Passed == fail || (err != nil) != fail {
				t.Fatalf("report %+v: %v", report, err)
			}
		})
	}
}

func TestValidationCIKeepsInstructionMarkers(t *testing.T) {
	pointer := "<!-- swarm:active:start -->\nCommitted\n<!-- swarm:active:end -->\n\n"
	repo, base := setupGoFastPassRepo(t, "  - name: committed\n    command: grep -q swarm:active AGENTS.md\n    timeout: 1m\n", map[string]string{"AGENTS.md": pointer})
	report, err := Validate(t.Context(), repo, nil, ValidateOptions{BaseSHA: base, CIMode: true})
	if err != nil || !report.Passed {
		t.Fatalf("%+v %v", report, err)
	}
}

func TestValidationInstructionRestoreFailure(t *testing.T) {
	repo, base := setupGoFastPassRepo(t, "  - name: unsafe\n    command: ln -s AGENTS.md CLAUDE.md\n    timeout: 1m\n", map[string]string{"AGENTS.md": "guide\n"})
	pointer := "<!-- swarm:active:start -->\nTask\n<!-- swarm:active:end -->\n\n"
	writeRepoFile(t, repo, "CLAUDE.md", pointer)
	report, err := Validate(t.Context(), repo, nil, ValidateOptions{BaseSHA: base})
	if err == nil || errors.Is(err, ErrRequiredCheckFailed) || report != nil {
		t.Fatalf("restoration became repairable/reusable: %+v %v", report, err)
	}
}

func TestValidationCancellationRestoresInstructions(t *testing.T) {
	repo, base := setupGoFastPassRepo(t, "  - name: cancelled\n    command: sleep 1\n    timeout: 1m\n", map[string]string{"AGENTS.md": "guide\n"})
	pointer := "<!-- swarm:active:start -->\nTask\n<!-- swarm:active:end -->\n\n"
	writeRepoFile(t, repo, "AGENTS.md", pointer+"guide\n")
	writeRepoFile(t, repo, "CLAUDE.md", pointer)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	report, err := Validate(ctx, repo, nil, ValidateOptions{BaseSHA: base, OnProgress: func(e progress.Event) {
		if e.Check == "cancelled" && e.Status == "started" {
			cancel()
		}
	}})
	if err == nil || report == nil || report.Repair != nil {
		t.Fatalf("cancelled report %+v %v", report, err)
	}
	for name, want := range map[string]string{"AGENTS.md": pointer + "guide\n", "CLAUDE.md": pointer} {
		data, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil || string(data) != want {
			t.Fatalf("cancel restoration %s %q %v", name, data, err)
		}
	}
}

func TestCandidateTrackerConfigValidation(t *testing.T) {
	t.Parallel()
	root := setupGitRepoForValidation(t)
	base := gitRevision(t, root, "HEAD")
	path := filepath.Join(root, ".swarm", "config.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, []byte("\ntracker: unknown\n")...), 0644); err != nil {
		t.Fatal(err)
	}
	_, err = Validate(context.Background(), root, &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}, ValidateOptions{BaseSHA: base})
	if err == nil || !strings.Contains(err.Error(), "tracker") || !strings.Contains(err.Error(), ".swarm/config.yaml") {
		t.Fatalf("invalid candidate tracker: %v", err)
	}
	if cfg, err := harness.LoadConfigAt(root, base); err != nil {
		t.Fatal(err)
	} else if value, _ := contract.ResolveTracker(cfg); value != "github" {
		t.Fatal(value)
	}
}

func TestCandidateTrackerDoesNotLoadExecutionPolicy(t *testing.T) {
	t.Parallel()
	root := setupGitRepoForValidation(t)
	base := gitRevision(t, root, "HEAD")
	path := filepath.Join(root, ".swarm", "config.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	candidate := strings.Replace(string(data), "mode: trusted-local", "mode: invalid-candidate-mode", 1) + "\ntracker: local\n"
	if err := os.WriteFile(path, []byte(candidate), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.LoadConfig(root); err == nil {
		t.Fatal("fixture must have invalid candidate execution policy")
	}
	report, err := Validate(context.Background(), root, &contract.WorkUnit{ID: "ISSUE-1", IssueNumber: 1}, ValidateOptions{BaseSHA: base})
	if err != nil || report == nil || !report.Passed {
		t.Fatalf("approved execution policy was replaced by candidate: %+v %v", report, err)
	}
}

// Load the repository policy rather than a copy that could drift from PR checks.
func repositoryCLIRegressionsChecks(t *testing.T) []contract.CheckSpec {
	t.Helper()
	spec, err := harness.LoadValidationSpec(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	wantCommands := map[string]string{
		"cli-regressions-a": "go test -timeout=20m -parallel=8 ./internal/cli -run '^TestC'",
		"cli-regressions-b": "go test -timeout=20m -parallel=8 ./internal/cli -run '^TestI'",
		"cli-regressions-c": "go test -timeout=20m -parallel=8 ./internal/cli -run '^Test[A-BD-HJ-M]'",
		"cli-regressions-d": "go test -timeout=20m -parallel=8 ./internal/cli -run '^Test([^A-M]|$)'",
	}
	var found []contract.CheckSpec
	seen := map[string]int{}
	for idx, check := range spec.RequiredChecks {
		if wantCmd, ok := wantCommands[check.Name]; ok {
			if check.Command != wantCmd {
				t.Fatalf("%s: want command %q, got %q", check.Name, wantCmd, check.Command)
			}
			if check.Timeout != "20m" {
				t.Fatalf("%s: want policy timeout 20m, got %q", check.Name, check.Timeout)
			}
			if check.Tier != "ci" || check.Scope != "affected" {
				t.Fatalf("%s: want tier=ci scope=affected, got tier=%q scope=%q", check.Name, check.Tier, check.Scope)
			}
			seen[check.Name] = idx % 8
			found = append(found, check)
		}
	}
	if len(found) != 4 {
		t.Fatalf("want four CLI regression partitions, got %d", len(found))
	}
	shards := map[int]bool{}
	for name, shard := range seen {
		if shards[shard] {
			t.Fatalf("CLI partition %s shares shard %d", name, shard+1)
		}
		shards[shard] = true
	}
	return found
}

func TestRepositoryCLIRegressionsPolicy(t *testing.T) {
	repositoryCLIRegressionsChecks(t)
}

func TestRepositoryCLIRegressionsRejectsNewFailure(t *testing.T) {
	checks := repositoryCLIRegressionsChecks(t)
	root := t.TempDir()
	cli := filepath.Join(root, "internal", "cli")
	if err := os.MkdirAll(cli, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "go.mod"), "module example.com/cli-policy-fixture\n\ngo 1.22\n")
	testFile := filepath.Join(cli, "regression_test.go")
	runAll := func() (string, error) {
		t.Helper()
		var combined strings.Builder
		var firstErr error
		for _, check := range checks {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			cmd := exec.CommandContext(ctx, "sh", "-c", check.Command)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "GOPROXY=off", "GOSUMDB=off")
			out, err := cmd.CombinedOutput()
			if ctx.Err() != nil {
				cancel()
				t.Fatalf("fixture command %s timed out: %v (%s)", check.Name, ctx.Err(), out)
			}
			cancel()
			combined.Write(out)
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return combined.String(), firstErr
	}
	for _, testName := range []string{"TestArbitraryFutureCLIRegression", "TestCFutureCLIRegression", "TestIFutureCLIRegression", "TestZArbitraryFutureCLIRegression", "Test_arbitraryFutureCLIRegression"} {
		source := func(body string) string {
			return "package cli\nimport \"testing\"\nfunc TestOrdinaryPassing(t *testing.T) {}\nfunc " + testName + "(t *testing.T) {" + body + "}\n"
		}
		write(testFile, source(`t.Fatal("arbitrary CLI failure reached")`))
		out, err := runAll()
		if err == nil || !strings.Contains(out, "--- FAIL: "+testName) || !strings.Contains(out, "arbitrary CLI failure reached") {
			t.Fatalf("%s: want failure from CLI regression partitions, got %v (%s)", testName, err, out)
		}
		write(testFile, source(""))
		if out, err := runAll(); err != nil {
			t.Fatalf("%s: passing control failed: %v (%s)", testName, err, out)
		}
	}
}

func TestCheckTimeoutHonoursPolicyUpToCeiling(t *testing.T) {
	for _, tc := range []struct {
		configured string
		want       time.Duration
	}{
		{"", defaultCheckTimeout},
		{"bad", defaultCheckTimeout},
		{"0s", defaultCheckTimeout},
		{"-5m", defaultCheckTimeout},
		{"5m", 5 * time.Minute},
		{"30m", 30 * time.Minute},
		{"3h", maxCheckTimeout},
	} {
		if got := checkTimeout(tc.configured); got != tc.want {
			t.Errorf("checkTimeout(%q) = %s, want %s", tc.configured, got, tc.want)
		}
	}
}

func TestRequiredCheckDurationHistory(t *testing.T) {
	useCacheRoot(t)
	repo := setupGitRepoForValidation(t)
	base := gitRevision(t, repo, "HEAD")
	// Use the repository's actual approved command when checking dispatch.
	spec, err := loadTrustedValidationSpec(repo, base)
	if err != nil {
		t.Fatal(err)
	}
	check := spec.RequiredChecks[0]
	policy := checkTimeout(check.Timeout)
	recorded := min(max(policy, time.Second), 25*time.Minute)
	recordRequiredDurations(t.Context(), repo, []CheckRunOutcome{{Name: check.Name, Command: check.Command, Passed: true, Duration: recorded}})
	if got := requiredCheckBudget(t.Context(), repo, check); got != max(policy, recorded*2) {
		t.Fatalf("budget %v", got)
	}
	budgets := []time.Duration{}
	report, err := Validate(t.Context(), repo, nil, ValidateOptions{BaseSHA: base, runCommand: func(ctx context.Context, cmd string, budget time.Duration, stdout, stderr io.Writer) error {
		budgets = append(budgets, budget)
		return nil
	}})
	if err != nil || !report.Passed || len(budgets) == 0 || budgets[len(budgets)-1] != max(policy, recorded*2) {
		t.Fatalf("dispatch %v: %+v %v", budgets, report, err)
	}
	check.Command += " "
	if got := requiredCheckBudget(t.Context(), repo, check); got != policy {
		t.Fatalf("changed command %v", got)
	}
	recordRequiredDurations(t.Context(), repo, []CheckRunOutcome{{Name: check.Name, Command: check.Command, Passed: true, Duration: 50 * time.Minute}})
	if got := requiredCheckBudget(t.Context(), repo, check); got != time.Hour {
		t.Fatalf("ceiling %v", got)
	}
	check.Name += "-different"
	if got := requiredCheckBudget(t.Context(), repo, check); got != policy {
		t.Fatalf("name reset %v", got)
	}
}

func TestRequiredCheckDeadlineAndCancellation(t *testing.T) {
	r := &checkRunner{worktree: t.TempDir(), home: t.TempDir()}
	c, err := r.runCheck(t.Context(), "deadline", "sleep 10", 100*time.Millisecond, nil)
	if err == nil || c.Outcome != OutcomeTimeLimit {
		t.Fatalf("%+v %v", c, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c, err = r.runCheck(ctx, "cancelled", "sleep 10", time.Second, nil)
	if err == nil || validLimit(c.Outcome) {
		t.Fatalf("parent cancellation classified as limit: %+v %v", c, err)
	}
	// All backends receive the centrally computed deadline.
	r.execution = contract.ExecutionConfig{Mode: contract.ExecutionIsolated, Backend: contract.BackendOCI}
	r.runOCI = func(ctx context.Context, _ string, budget time.Duration, _, _ io.Writer) error {
		if budget != 20*time.Millisecond {
			t.Errorf("OCI budget %v", budget)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	c, err = r.runCheck(t.Context(), "OCI", "fake runtime", 20*time.Millisecond, nil)
	if err == nil || c.Outcome != OutcomeTimeLimit {
		t.Fatalf("OCI: %+v %v", c, err)
	}
}

// requiredReceive bounds every synchronization wait, including negative controls.
func requiredReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("required check synchronization timed out")
	}
	var zero T
	return zero
}

func TestRequiredChecksConcurrency(t *testing.T) {
	for _, tc := range []struct{ checks, cpus, want int }{{0, 0, 0}, {1, 0, 1}, {9, 2, 2}, {2, 99, 2}} {
		if got := requiredCheckParallelism(tc.checks, tc.cpus); got != tc.want {
			t.Fatalf("bound: %d != %d", got, tc.want)
		}
	}
	for _, bound := range []int{1, 2, 4} {
		t.Run(fmt.Sprint(bound), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			entered := make(chan string, 4)
			releases := make(chan struct{})
			var active, maximum, calls atomic.Int32
			runner := &checkRunner{runCommand: func(ctx context.Context, command string, _ time.Duration, _, _ io.Writer) error {
				n := active.Add(1)
				defer active.Add(-1)
				calls.Add(1)
				for old := maximum.Load(); n > old; old = maximum.Load() {
					if maximum.CompareAndSwap(old, n) {
						break
					}
				}
				entered <- command
				select {
				case <-releases:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			jobs := []requiredCheckJob{{"a", "a", time.Minute}, {"b", "b", time.Minute}, {"c", "c", time.Minute}, {"d", "d", time.Minute}}
			done := make(chan struct{})
			var outcomes []CheckRunOutcome
			go func() {
				defer close(done)
				runner.runRequiredChecks(ctx, jobs, bound, nil, func(o CheckRunOutcome, _ error) { outcomes = append(outcomes, o) })
			}()
			for i := 0; i < 4; i++ {
				name := requiredReceive(t, entered)
				if bound == 1 && name != jobs[i].name {
					t.Fatalf("serial dispatch: %s", name)
				}
				// Fill every available worker before releasing any: serial scheduling deadlocks here.
				if i == bound-1 || i >= bound {
					releases <- struct{}{}
				}
			}
			for i := 1; i < bound; i++ {
				releases <- struct{}{}
			}
			requiredReceive(t, done)
			if maximum.Load() != int32(bound) || calls.Load() != 4 || len(outcomes) != 4 {
				t.Fatalf("bound %d: maximum=%d calls=%d outcomes=%d", bound, maximum.Load(), calls.Load(), len(outcomes))
			}
		})
	}
	(&checkRunner{}).runRequiredChecks(t.Context(), nil, 0, nil, func(CheckRunOutcome, error) { t.Fatal("empty policy ran") })
}

func requiredPolicyRepo(t *testing.T) (string, string) {
	t.Helper()
	repo := setupGitRepoForValidation(t)
	policy := "required_checks:\n"
	for _, name := range []string{"a", "b", "c"} {
		policy += fmt.Sprintf("  - name: %s\n    command: %s\n    timeout: 1m\n", name, name)
	}
	policy += "protected_paths:\n  - protected/**\n"
	if err := os.WriteFile(filepath.Join(repo, ".swarm/validation/required-checks.yaml"), []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "parallel policy"}} {
		if out, err := gitfixture.Command(t, repo, args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	return repo, gitRevision(t, repo, "HEAD")
}

func TestRequiredChecksPolicyOrder(t *testing.T) { testRequiredChecksPolicyOrder(t, false) }
func TestRequiredChecksProgressSessionPolicyOrder(t *testing.T) {
	testRequiredChecksPolicyOrder(t, true)
}

func testRequiredChecksPolicyOrder(t *testing.T, withSession bool) {
	repo, base := requiredPolicyRepo(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan string, 3)
	completed := make(chan string, 3)
	releases := map[string]chan struct{}{"a": make(chan struct{}), "b": make(chan struct{}), "c": make(chan struct{})}
	events := make(chan progress.Event, 32)
	session := progress.New(ctx, 1, 0, func(e progress.Event) { events <- e }, make(chan time.Time), time.Now, func() {})
	<-events
	session.Next("validation")
	<-events
	<-events
	defer session.Finish("completed")
	var raw, visible []progress.Event
	var observing atomic.Bool
	type result struct {
		report *ValidationReport
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := Validate(ctx, repo, nil, ValidateOptions{BaseSHA: base, CIMode: true, requiredCheckWorkers: 3,
			runCommand: func(ctx context.Context, command string, _ time.Duration, out, _ io.Writer) error {
				entered <- command
				select {
				case <-releases[command]:
				case <-ctx.Done():
					return ctx.Err()
				}
				fmt.Fprint(out, "PRIVATE_OUTPUT")
				completed <- command
				if command == "a" || command == "b" {
					return errors.New("intentional " + command)
				}
				return nil
			}, OnProgress: func(e progress.Event) {
				if strings.HasPrefix(e.Check, "preparation:") {
					return
				}
				if observing.Swap(true) {
					t.Error("concurrent observer")
				}
				defer observing.Store(false)
				raw = append(raw, e)
				if withSession {
					session.Observe(e)
					visible = append(visible, <-events)
				}
			}})
		done <- result{report, err}
	}()
	for i := 0; i < 3; i++ {
		requiredReceive(t, entered)
	}
	for _, name := range []string{"c", "b", "a"} {
		close(releases[name])
		if got := requiredReceive(t, completed); got != name {
			t.Fatalf("completion %s", got)
		}
	}
	got := requiredReceive(t, done)
	if got.err == nil || got.report == nil || got.report.Passed || !strings.Contains(got.err.Error(), `check "a"`) {
		t.Fatalf("result %+v %v", got.report, got.err)
	}
	if len(raw) != 6 {
		t.Fatalf("raw events %+v", raw)
	}
	lastRow, lastDetail := -1, -1
	for i, name := range []string{"a", "b", "c"} {
		o := got.report.CheckOutcomes[i]
		if o.Name != name {
			t.Fatalf("outcome order %+v", got.report.CheckOutcomes)
		}
		row := strings.Index(got.report.Artifact.Body, "| `"+name+"`")
		detail := strings.Index(got.report.Artifact.Body, "### Output: `"+name+"`")
		if row <= lastRow || detail <= lastDetail {
			t.Fatal("unordered report")
		}
		lastRow, lastDetail = row, detail
		status := "FAIL"
		if name == "c" {
			status = "PASS"
		}
		for _, stream := range [][]progress.Event{visible, raw} {
			if len(stream) == 0 {
				continue
			}
			start, end := stream[2*i], stream[2*i+1]
			if start.Check != name || start.Status != "started" || end.Check != name || end.Status != status || end.StageElapsed != o.Duration {
				t.Fatalf("lifecycle %+v", stream)
			}
			if strings.Contains(fmt.Sprint(stream), "PRIVATE_OUTPUT") {
				t.Fatal("output leaked")
			}
		}
	}
}

func TestRequiredChecksCancellation(t *testing.T) {
	for _, mode := range []string{"running", "queued", "started", "nil-after-cancel"} {
		t.Run(mode, func(t *testing.T) {
			repo, base := requiredPolicyRepo(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			entered := make(chan struct{}, 3)
			var active, calls atomic.Int32
			type result struct {
				report *ValidationReport
				err    error
			}
			done := make(chan result, 1)
			bound := 3
			if mode == "queued" {
				bound = 1
			}
			go func() {
				report, err := Validate(ctx, repo, nil, ValidateOptions{BaseSHA: base, CIMode: true, requiredCheckWorkers: bound,
					OnProgress: func(e progress.Event) {
						if mode == "started" && e.Check == "a" && e.Status == "started" {
							cancel()
						}
					},
					runCommand: func(ctx context.Context, _ string, _ time.Duration, _, _ io.Writer) error {
						active.Add(1)
						defer active.Add(-1)
						calls.Add(1)
						entered <- struct{}{}
						<-ctx.Done()
						if mode == "nil-after-cancel" {
							return nil
						}
						return ctx.Err()
					}})
				done <- result{report, err}
			}()
			if mode != "started" {
				for i := 0; i < bound; i++ {
					requiredReceive(t, entered)
				}
				cancel()
			}
			got := requiredReceive(t, done)
			if !errors.Is(got.err, context.Canceled) || got.report == nil || got.report.Passed || got.report.Artifact.Verdict != "FAIL" || got.report.Timings.Checks.Status != "FAIL" || len(got.report.CheckOutcomes) != 3 || active.Load() != 0 || calls.Load() != 3 {
				t.Fatalf("cancelled pass: %+v err=%v active=%d calls=%d", got.report, got.err, active.Load(), calls.Load())
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	count := 0
	runner := &checkRunner{runCommand: func(ctx context.Context, _ string, _ time.Duration, _, _ io.Writer) error { return ctx.Err() }}
	runner.runRequiredChecks(ctx, []requiredCheckJob{{"a", "a", time.Minute}}, 1, nil, func(o CheckRunOutcome, err error) {
		count++
		if o.Passed || !errors.Is(err, context.Canceled) {
			t.Error("cancelled success")
		}
	})
	if count != 1 {
		t.Fatal("missing cancelled outcome")
	}
}

func TestFormatInfrastructureCause(t *testing.T) {
	for _, tc := range []struct{ label, want string }{
		{"native pre-exec handshake", "[swarm: infrastructure cause: native pre-exec handshake]"},
		{"native\x1b[31m\nhandshake", "[swarm: infrastructure cause: native\\x1b[31m\\nhandshake]"},
	} {
		if got := formatInfrastructureCause(tc.label); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestRequiredCheckInfrastructureCause(t *testing.T) {
	secret := "/home/synthetic-user/private synthetic-host ENV=secret\x1b[31m\n"
	cmd := exec.Command("sh", "-c", "printf 'native pre-exec handshake: command-marker'; exit 7")
	commandOutput, exitErr := cmd.CombinedOutput()
	if exitErr == nil {
		t.Fatal("expected exit error")
	}
	for _, tc := range []struct {
		name, output, label string
		err                 error
		infra               bool
		code                int
	}{
		{"handshake", string(commandOutput), "native pre-exec handshake", errors.Join(fmt.Errorf("%w: %w", sandbox.ErrNativePreExec, errors.New(secret)), exitErr), true, 7},
		{"generic", "helper stderr\n", "infrastructure failure", errors.New(secret), true, 1},
		{"long", strings.Repeat("helper line\n", 10000), "native pre-exec handshake", fmt.Errorf("%w: %w", sandbox.ErrNativePreExec, errors.New(secret)), true, 1},
		{"command_exit", string(commandOutput), "", exitErr, false, 7},
		{"success", "success marker", "", nil, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &checkRunner{worktree: t.TempDir(), home: t.TempDir(), runCommand: func(_ context.Context, _ string, _ time.Duration, stdout, stderr io.Writer) error {
				io.WriteString(stderr, tc.output)
				return tc.err
			}}
			got, err := r.runCheck(t.Context(), tc.name, "fixture", time.Minute, nil)
			if err != tc.err || got.InfrastructureError != tc.infra || got.ExitCode != tc.code {
				t.Fatalf("classification: %+v %v", got, err)
			}
			if tc.name == "handshake" {
				summary := diagnoseRepair(t.Context(), r, &ValidationReport{CheckOutcomes: []CheckRunOutcome{got}})
				if len(summary.FailedChecks) != 1 || !summary.FailedChecks[0].InfrastructureError || summary.FailedChecks[0].ExitCode != 7 || !summary.RetryWithoutRepair() {
					t.Fatalf("startup evidence did not survive repair diagnosis: %+v", summary)
				}
			}
			if tc.label == "" {
				if got.Output != tc.output || strings.Contains(got.OutputTail, "infrastructure cause") {
					t.Fatalf("changed command output: %+v", got)
				}
				if tc.err != nil && got.OutputTail != tc.output {
					t.Fatal("changed exit tail")
				}
				return
			}
			line := "[swarm: infrastructure cause: " + tc.label + "]"
			if got.Output != strings.TrimSuffix(tc.output, "\n")+"\n"+line+"\n" || !strings.HasSuffix(got.OutputTail, line) {
				t.Fatal("missing cause or changed helper output")
			}
			for _, sentinel := range []string{"/home/", "synthetic-user", "synthetic-host", "ENV=secret", "\x1b"} {
				if strings.Contains(got.Output, sentinel) || strings.Contains(got.OutputTail, sentinel) {
					t.Fatal("private context leaked")
				}
			}
			if len(got.OutputTail) > diagnosticBytes || strings.Count(got.OutputTail, "\n") >= diagnosticLines {
				t.Fatal("tail bounds")
			}
		})
	}
	t.Run("real_launch", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("native control-pipe fixture requires Linux")
		}
		path := filepath.Join(t.TempDir(), "native-cause.json")
		cmd := exec.CommandContext(t.Context(), "go", "test", "-count=1", "-run", "^TestNativeFailureCause$/^launch$", "../sandbox")
		cmd.Env = append(os.Environ(), "SWARM_NATIVE_CAUSE_RESULT="+path)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("native launch fixture: %v\n%s", err, out)
		}
		var launch struct {
			PreExec  bool
			ExitCode *int
			Stdout   string
			Stderr   string
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &launch); err != nil {
			t.Fatal(err)
		}
		if !launch.PreExec {
			t.Fatal("launcher did not report a typed pre-exec cause")
		}

		// Recreate the typed error from the fixture's structured evidence.
		// Output is forwarded separately and never used to infer the cause.
		var runErr error = sandbox.ErrNativePreExec
		wantCode := 1
		if launch.ExitCode != nil {
			wantCode = *launch.ExitCode
			script := `exit "$1"`
			if wantCode == -1 {
				script = `kill -KILL "$$"`
			}
			err := exec.CommandContext(t.Context(), "sh", "-c", script, "exit-fixture", strconv.Itoa(wantCode)).Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != wantCode {
				t.Fatalf("could not reproduce helper exit %d: %v", wantCode, err)
			}
			runErr = errors.Join(runErr, exitErr)
		}
		r := &checkRunner{worktree: t.TempDir(), home: t.TempDir(), runCommand: func(_ context.Context, _ string, _ time.Duration, stdout, stderr io.Writer) error {
			io.WriteString(stdout, launch.Stdout)
			io.WriteString(stderr, launch.Stderr)
			return runErr
		}}
		got, err := r.runCheck(t.Context(), "native", "fixture", time.Minute, nil)
		if !errors.Is(err, sandbox.ErrNativePreExec) || !got.InfrastructureError || got.ExitCode != wantCode {
			t.Fatalf("classification: %+v %v", got, err)
		}
		const line = "[swarm: infrastructure cause: native pre-exec handshake]"
		if !strings.HasSuffix(got.Output, line+"\n") || !strings.HasSuffix(got.OutputTail, line) {
			t.Fatalf("missing native cause in output %q or tail %q", got.Output, got.OutputTail)
		}
	})
}

const npmCIRecipe = "npm ci --prefer-offline --no-audit --no-fund && npm run lint"

func TestRequiredChecksNpmCIExclusive(t *testing.T) {
	native := contract.ExecutionConfig{Mode: contract.ExecutionIsolated, Backend: contract.BackendNative}
	oci := contract.ExecutionConfig{Mode: contract.ExecutionIsolated, Backend: contract.BackendOCI}
	local := contract.ExecutionConfig{Mode: contract.ExecutionTrustedLocal}
	for _, tc := range []struct {
		name      string
		execution contract.ExecutionConfig
		ci        bool
		groups    [][]string
	}{
		{"writer-first", local, false, [][]string{{npmCIRecipe}, {"reader"}}},
		{"reader-first", native, true, [][]string{{"reader"}, {npmCIRecipe}}},
		{"two-writers", native, true, [][]string{{npmCIRecipe}, {"npm ci && npm run build"}}},
		{"readers-overlap", local, false, [][]string{{"reader-a", "reader-b"}, {npmCIRecipe}, {"reader-c", "reader-d"}}},
		{"private-native", native, false, [][]string{{npmCIRecipe, "npm ci && npm run build"}}},
		{"private-oci", oci, false, [][]string{{npmCIRecipe, "npm ci && npm run build"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var jobs []requiredCheckJob
				for _, group := range tc.groups {
					for _, command := range group {
						jobs = append(jobs, requiredCheckJob{command, command, time.Minute})
					}
				}
				entered := make(chan string, len(jobs))
				releases := make(chan struct{})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var active atomic.Int32
				var writer atomic.Bool
				var contention atomic.Bool
				r := &checkRunner{execution: tc.execution, runnerIsolated: tc.ci, runCommand: func(ctx context.Context, command string, _ time.Duration, _, _ io.Writer) error {
					// Keep the entire invocation occupied until its simulated reader exits.
					active.Add(1)
					defer active.Add(-1)
					if (tc.ci || tc.execution.Mode == local.Mode) && strings.HasPrefix(command, "npm ci ") {
						writer.Store(true)
						defer writer.Store(false)
					}
					if writer.Load() && active.Load() > 1 {
						contention.Store(true)
					}
					entered <- command
					select {
					case <-releases:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}}
				var outcomes []CheckRunOutcome
				done := make(chan struct{})
				go func() {
					defer close(done)
					r.runRequiredChecks(ctx, jobs, 2, nil, func(o CheckRunOutcome, _ error) {
						outcomes = append(outcomes, o)
					})
				}()
				for _, group := range tc.groups {
					synctest.Wait()
					if contention.Load() {
						t.Fatal("concurrent checkout occupation during npm ci recipe")
					}
					seen := make(map[string]bool)
					for len(entered) > 0 {
						seen[<-entered] = true
					}
					if len(seen) != len(group) || active.Load() != int32(len(group)) {
						t.Fatalf("active commands %v, want %v", seen, group)
					}
					for _, command := range group {
						if !seen[command] {
							t.Fatalf("active commands %v, want %v", seen, group)
						}
					}
					for range group {
						releases <- struct{}{}
					}
				}
				<-done
				if len(outcomes) != len(jobs) {
					t.Fatalf("outcomes = %+v", outcomes)
				}
				for i, o := range outcomes {
					if !o.Passed || o.Command != jobs[i].command {
						t.Fatalf("outcome %d = %+v", i, o)
					}
				}
			})
		})
	}
}

func TestRequiredCheckNpmCISignature(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    bool
	}{
		{npmCIRecipe, true},
		{" \tnpm\tci  ", true},
		{"prepare &&npm ci; npm run lint", true},
		{"prepare\nnpm ci|tee log", true},
		{"(npm ci)", true},
		{"npm " + "\\\n" + "ci", true},
		{"npm run lint", false},
		{"npm citrus", false},
		{"not-npm ci", false},
		{"npm-ci", false},
		{"echo npm ci", false},
		{"printf 'example; npm ci && npm run lint'", false},
		{`printf "example; npm ci"`, false},
		{`echo escaped\; npm ci`, false},
		{"# example; npm ci", false},
	} {
		if got := isNpmCICommand(tc.command); got != tc.want {
			t.Errorf("isNpmCICommand(%q) = %t, want %t", tc.command, got, tc.want)
		}
	}
}

func TestRequiredChecksNpmCISeparateRunners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		defer close(release)
		// Each runner has enough jobs to activate its exclusive dispatch path.
		jobs := []requiredCheckJob{{"install", npmCIRecipe, time.Minute}, {"reader", "true", time.Minute}}
		for range 2 {
			r := &checkRunner{runCommand: func(_ context.Context, command string, _ time.Duration, _, _ io.Writer) error {
				if command == npmCIRecipe {
					entered <- struct{}{}
					<-release
				}
				return nil
			}}
			go r.runRequiredChecks(t.Context(), jobs, 2, nil, func(CheckRunOutcome, error) {})
		}
		synctest.Wait()
		if len(entered) != 2 {
			t.Fatalf("running installers = %d, want 2", len(entered))
		}
	})
}

func TestRequiredChecksNpmCICancellation(t *testing.T) {
	for _, first := range []string{"reader", "install"} {
		t.Run(first+"-active", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				jobs := []requiredCheckJob{{"reader", "echo unexpected-shell-start", time.Minute}, {"install", npmCIRecipe, time.Minute}}
				if first == "install" {
					jobs[0], jobs[1] = jobs[1], jobs[0]
				}
				entered, cleanup := make(chan struct{}), make(chan struct{})
				defer close(cleanup)
				r := &checkRunner{}
				r.runCommand = func(ctx context.Context, command string, _ time.Duration, out, errOut io.Writer) error {
					if command == jobs[0].command {
						close(entered)
						<-ctx.Done()
						<-cleanup
						return nil // A late success must still be reported as canceled.
					}
					return r.runOnHost(ctx, command, out, errOut)
				}
				var events []progress.Event
				var outcomes []CheckRunOutcome
				var errs []error
				done := make(chan struct{})
				go func() {
					defer close(done)
					r.runRequiredChecks(ctx, jobs, 2, func(e progress.Event) { events = append(events, e) }, func(o CheckRunOutcome, err error) {
						outcomes = append(outcomes, o)
						errs = append(errs, err)
					})
				}()
				<-entered
				cancel()
				synctest.Wait()
				select {
				case <-done:
					t.Fatal("returned before active command cleanup")
				default:
				}
				cleanup <- struct{}{}
				<-done
				if len(outcomes) != 2 || len(events) != 4 {
					t.Fatalf("outcomes = %+v, events = %+v", outcomes, events)
				}
				for i, job := range jobs {
					o := outcomes[i]
					if o.Name != job.name || o.Passed || o.Output != "" || !errors.Is(errs[i], context.Canceled) {
						t.Fatalf("outcome = %+v, error = %v", o, errs[i])
					}
					start, end := events[2*i], events[2*i+1]
					if start.Check != job.name || start.Status != "started" || end.Check != job.name || end.Status != "FAIL" {
						t.Fatalf("events = %+v", events)
					}
				}
			})
		})
	}
}

func TestRequiredChecksNpmCICIMode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux CI host fixture")
	}
	for _, tool := range []string{"npm", "node"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("offline fixture requires %s: %v", tool, err)
		}
	}
	repo := setupGitRepoForValidation(t)
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(message string) string {
		t.Helper()
		for _, args := range [][]string{{"add", "."}, {"commit", "-qm", message}} {
			if out, err := gitfixture.Command(t, repo, args...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v (%s)", args, err, out)
			}
		}
		return gitRevision(t, repo, "HEAD")
	}
	const policyPath = ".swarm/validation/required-checks.yaml"
	const reader = "sh reader.sh sibling-reader"
	write(policyPath, fmt.Sprintf("required_checks:\n  - name: lint\n    command: %q\n    timeout: 1m\n  - name: reader\n    command: %q\n    timeout: 1m\nprotected_paths:\n  - .swarm/validation/**\n", npmCIRecipe, reader))
	base := commit("trusted required checks")
	write(policyPath, "required_checks:\n  - name: candidate-policy\n    command: exit 99\n    timeout: 1m\n")
	write(".npmrc", "offline=true\n")
	write("package.json", `{"name":"offline-fixture","version":"1.0.0","scripts":{"lint":"sh reader.sh candidate-lint"}}`)
	write("package-lock.json", `{"name":"offline-fixture","version":"1.0.0","lockfileVersion":3,"packages":{"":{"name":"offline-fixture","version":"1.0.0"}}}`)
	write("reader.sh", `set -eu
mkdir checkout-reader
trap 'rmdir checkout-reader' EXIT
printf '%s\n' "$1"
exit "${2:-0}"
`)
	head := commit("candidate npm inputs and policy edit")
	validate := func() (*ValidationReport, error) {
		t.Helper()
		return Validate(t.Context(), repo, nil, ValidateOptions{
			BaseSHA: base, CIMode: true, RunnerIsolated: true, ReportProtectedChanges: true, requiredCheckWorkers: 2,
		})
	}
	report, err := validate()
	if err != nil || report == nil || !report.Passed || report.BaseSHA != base || report.HeadSHA != head ||
		len(report.ProtectedChanges) != 1 || report.ProtectedChanges[0] != policyPath || len(report.CheckOutcomes) != 2 {
		t.Fatalf("CI result = %+v, error = %v", report, err)
	}
	for i, want := range []struct{ name, command, output string }{
		{"lint", npmCIRecipe, "candidate-lint\n"},
		{"reader", reader, "sibling-reader\n"},
	} {
		o := report.CheckOutcomes[i]
		if !o.Passed || o.Name != want.name || o.Command != want.command || !strings.Contains(o.Output, want.output) {
			t.Fatalf("check %d = %+v", i, o)
		}
	}

	write("package.json", `{"name":"offline-fixture","version":"1.0.0","scripts":{"lint":"sh reader.sh candidate-failure 7"}}`)
	commit("candidate lint failure")
	report, err = validate()
	if !errors.Is(err, ErrRequiredCheckFailed) || report == nil || report.Passed || len(report.CheckOutcomes) != 2 {
		t.Fatalf("failing CI result = %+v, error = %v", report, err)
	}
	failed, sibling := report.CheckOutcomes[0], report.CheckOutcomes[1]
	if failed.Passed || failed.ExitCode != 7 || !strings.Contains(failed.Output, "candidate-failure\n") ||
		!sibling.Passed || sibling.Output != "sibling-reader\n" {
		t.Fatalf("failed lint = %+v, sibling = %+v", failed, sibling)
	}
}

func TestScratchGoCachePrimerWithExclusiveNpmCI(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"go": `#!/bin/sh
set -eu
case "$1" in
  build) printf 'build\n' >> order ;;
  vet) test "$(cat order)" = "$(printf 'build\nnpm')"; printf 'vet\n' >> order ;;
  *) exit 1 ;;
esac
`,
		"npm": `#!/bin/sh
set -eu
test "$(cat order)" = build
printf 'npm\n' >> order
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := &checkRunner{
		worktree: dir, home: t.TempDir(), runnerIsolated: true,
		buildCaches: []sandbox.BuildCache{{Ecosystem: "go", EnvKey: "GOCACHE", Dir: t.TempDir()}},
	}
	jobs := []requiredCheckJob{
		{"vet", "go vet ./...", time.Minute},
		{"install", "npm ci", time.Minute},
		{"build", "go build ./...", time.Minute},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var names []string
	r.runRequiredChecks(ctx, jobs, 2, nil, func(o CheckRunOutcome, err error) {
		names = append(names, o.Name)
		if err != nil || !o.Passed {
			t.Errorf("check = %+v, error = %v", o, err)
		}
	})
	order, err := os.ReadFile(filepath.Join(dir, "order"))
	if err != nil || string(order) != "build\nnpm\nvet\n" || strings.Join(names, ",") != "vet,install,build" {
		t.Fatalf("execution order = %q (%v), result order = %v", order, err, names)
	}
}
