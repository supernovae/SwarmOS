package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/supernovae/swarmos/internal/progress"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/process"
	"github.com/supernovae/swarmos/internal/safefs"
	"github.com/supernovae/swarmos/internal/sandbox"
	"github.com/supernovae/swarmos/internal/workspace"
)

type CLIAdapter struct {
	executionPolicy  contract.ExecutionConfig
	executionMode    string
	authentication   string
	agentName        string
	driver           string
	binary           string
	prefixArgs       []string
	model            string
	effort           string
	envAllow         []string
	sandboxRuntime   string
	reviewNetwork    bool
	containerRuntime string
	container        string
	lookupEnv        func(string) (string, bool)
	inspections      *sandbox.InspectionSession
	inspectionPolicy string
}

func (a *CLIAdapter) Name() string {
	return a.agentName
}

func (a *CLIAdapter) Available() (string, bool) {
	path, err := exec.LookPath(a.binary)
	if err != nil {
		return "", false
	}
	return path, true
}

func (a *CLIAdapter) Provenance(role string, readOnly bool) contract.RoleAttestation {
	agentName := a.agentName
	if agentName == "" {
		agentName = a.driver
	}
	harnessName := a.driver
	if harnessName == "" {
		harnessName = a.agentName
	}
	var version string
	if a.sandboxRuntime == "container" {
		base := filepath.Base(strings.TrimSpace(a.container))
		if base == "" || base == "." || base == "/" {
			version = "container:unknown"
		} else {
			version = "container:" + base
		}
	} else {
		// Provenance collection must never execute a configured worker binary
		// outside its boundary, including a supposedly harmless --version probe.
		version = "unknown"
	}
	model := strings.TrimSpace(a.model)
	if model == "" {
		model = "default"
	}
	boundary := "host"
	if readOnly || a.executionMode == contract.ExecutionIsolated {
		if a.sandboxRuntime != "" {
			boundary = a.sandboxRuntime
		} else if runtime.GOOS == "darwin" {
			boundary = "sandbox-exec"
		} else {
			boundary = "bwrap"
		}
	}
	return contract.RoleAttestation{
		ExecutionMode:  a.executionMode,
		Authentication: a.authentication,
		Role:           role,
		Agent:          agentName,
		Harness:        harnessName,
		HarnessVersion: version,
		Model:          model,
		Effort:         a.effort,
		Sandbox:        boundary,
	}
}

func (req RunRequest) systemPromptPath() string {
	if req.SystemPrompt == "" {
		return ".swarm/active/SYSTEM_PROMPT.md"
	}
	return req.SystemPrompt
}

func (req RunRequest) taskWithBundle() string {
	return fmt.Sprintf("Read %s and .swarm/active/WORKUNIT.md first.\n\n%s", req.systemPromptPath(), req.TaskPrompt)
}

func (a *CLIAdapter) BuildCommand(req RunRequest) (string, []string) {
	sysFile := req.systemPromptPath()
	headless := strings.EqualFold(req.Mode, "headless") || req.Mode == ""
	taskPrompt := req.TaskPrompt
	if headless || req.SystemPrompt != "" {
		taskPrompt = req.taskWithBundle()
	}

	var args []string
	switch a.driver {
	case "claude":
		if headless {
			args = []string{"-p", "--append-system-prompt-file", sysFile, req.TaskPrompt}
		} else {
			args = []string{"--append-system-prompt-file", sysFile, req.TaskPrompt}
		}
	case "omp":
		if headless {
			args = []string{"-p", "--no-pty", "--append-system-prompt", sysFile, req.TaskPrompt}
		} else {
			args = []string{"--append-system-prompt", sysFile, req.TaskPrompt}
		}
	case "codex", "dot":
		if headless {
			args = []string{"exec", taskPrompt}
		} else {
			args = []string{taskPrompt}
		}
	case "grok":
		if headless {
			args = []string{"-p", taskPrompt}
		} else {
			args = []string{taskPrompt}
		}
	case "opencode":
		if headless {
			args = []string{"run", "--standalone", taskPrompt}
		} else {
			args = []string{"mini", "--standalone", "--prompt", taskPrompt}
		}
	default:
		args = []string{req.taskWithBundle()}
	}
	if req.Model != "" {
		switch a.driver {
		case "claude", "codex", "omp":
			args = append([]string{"--model", req.Model}, args...)
		case "opencode":
			args = append(args, "--model", req.Model)
		}
	}
	if a.effort != "" {
		switch a.driver {
		case "claude":
			args = append([]string{"--effort", a.effort}, args...)
		case "codex":
			args = append([]string{"-c", sandbox.CodexEffortConfig(a.effort)}, args...)
		}
	}
	return a.binary, append(append([]string(nil), a.prefixArgs...), args...)
}

func (a *CLIAdapter) Run(ctx context.Context, req RunRequest) (result *RunResult, runErr error) {
	defer progress.ActivityFrom(ctx).Role(req.Role, a.driver, time.Now())()
	collector := &GuidanceCollector{}
	collector.Delivered(req.OperatorInstructions)
	defer func() {
		if result != nil {
			result.Guidance = append(collector.Messages(), result.Guidance...)
		}
	}()
	defer func() {
		runErr = safeRunFailure(ctx, req.Role, req.WorktreePath, result, runErr, a.sandboxRuntime != "container" && (a.driver == "claude" || a.driver == "codex" || a.driver == "opencode" || a.driver == "omp"))
	}()
	observation := newRunObservation(a.driver)
	defer func() {
		if result != nil {
			result.Telemetry = observation.telemetry(req.Role, result.Attestation.Harness)
		}
	}()
	if a.executionMode == contract.ExecutionIsolated {
		return a.runIsolated(ctx, req, &observation.lifecycle)
	}
	preflight := time.Now()
	var launchGuard func() error
	if a.driver == "opencode" && a.sandboxRuntime != "container" {

		_, guard, err := a.inspections.InspectDelegatedHarnessForLaunch(ctx, a.driver, a.binary, a.inspectionPolicy)
		if err != nil {
			return nil, err
		}
		launchGuard = guard
	}
	bin, args := a.BuildCommand(req)
	if a.sandboxRuntime != "container" {
		resolvedBin, err := exec.LookPath(bin)
		if err != nil {
			return nil, fmt.Errorf("resolve agent %q binary %q: %w", a.agentName, bin, err)
		}
		bin = resolvedBin
	}
	fullCmd := append([]string{bin}, args...)
	observation.lifecycle.Preflight = durationSince(preflight)
	setup := time.Now()
	agentHome, err := os.MkdirTemp("", "swarm-agent-home-*")
	if err != nil {
		return nil, fmt.Errorf("create isolated agent home: %w", err)
	}
	defer os.RemoveAll(agentHome)
	agentHome, err = filepath.EvalSymlinks(agentHome)
	if err != nil {
		return nil, fmt.Errorf("resolve isolated agent home: %w", err)
	}
	for _, path := range []string{agentHome, filepath.Join(agentHome, ".config"), filepath.Join(agentHome, ".cache"), filepath.Join(agentHome, ".local", "share"), filepath.Join(agentHome, "tmp")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
	}
	var cmd *exec.Cmd
	var containerIDFile string
	if req.ReadOnly && a.sandboxRuntime == "container" {
		controlDir, err := os.MkdirTemp("", "swarm-container-control-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(controlDir)
		containerIDFile = filepath.Join(controlDir, "container.id")
	}
	if req.ReadOnly {
		cmd, err = sandbox.ReadOnlyCommand(req.WorktreePath, filepath.Join(req.WorktreePath, ".swarm", "active-output"), bin, args, sandbox.Options{
			Runtime: a.sandboxRuntime, ContainerRuntime: a.containerRuntime, ContainerImage: a.container,
			ContainerIDFile: containerIDFile, Home: agentHome, DenyPaths: req.DenyPaths,
			AllowNetwork: a.reviewNetwork, Env: a.envAllow,
		})
		if err != nil {
			return nil, err
		}
	} else {
		cmd = exec.Command(bin, args...)
		cmd.Dir = req.WorktreePath
	}
	cmd.Env = restrictedEnvWithLookup(a.envAllow, agentHome, a.lookupEnv)
	process.Configure(cmd)
	cmd.WaitDelay = time.Second

	var outBuf process.Output
	transcript := newDiagnosticsTail()
	if strings.EqualFold(req.Mode, "interactive") && !req.ReadOnly {
		cmd.Stdin = os.Stdin
		cmd.Stdout = io.MultiWriter(os.Stdout, &outBuf, transcript, progress.ActivityFrom(ctx).Writer(time.Now))
		cmd.Stderr = io.MultiWriter(os.Stderr, &outBuf, transcript, progress.ActivityFrom(ctx).Writer(time.Now))
	} else {
		capture := io.MultiWriter(&outBuf, transcript, progress.ActivityFrom(ctx).Writer(time.Now))
		cmd.Stdout, cmd.Stderr = capture, capture
	}
	observation.lifecycle.Setup = durationSince(setup)
	if launchGuard != nil {
		if err := launchGuard(); err != nil {
			return nil, err
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start agent %q: %w", a.agentName, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		process.Stop(cmd)
		err = <-done
		if err == nil {
			err = ctx.Err()
		}
	}
	process.Stop(cmd)
	// The harness has exited; its session log, if any, is in the run's own HOME.
	observation.lifecycle.ObserveScratch(agentHome)
	if err != nil && containerIDFile != "" {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = errors.Join(err, sandbox.RemoveContainer(cleanupCtx, cmd.Path, cmd.Env, containerIDFile))
		cancel()
	}
	att := a.Provenance(req.Role, req.ReadOnly)
	if strings.TrimSpace(req.Model) != "" {
		att.Model = strings.TrimSpace(req.Model)
	}
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
		return &RunResult{Agent: a.agentName, Role: req.Role, ExitCode: exitCode, Attestation: att, transcript: transcript}, err
	}
	return &RunResult{Agent: a.agentName, Role: req.Role, Command: fullCmd, ExitCode: 0, Output: outBuf.String(), Attestation: att}, nil
}

// MockRunner is a deterministic adapter for unit/CI tests and offline dry-runs (--agent mock).
type MockRunner struct {
	ReviewVerdict string // defaults to "APPROVED" unless SWARM_MOCK_VERDICT is set
	// lookupEnv reads SWARM_MOCK_VERDICT and SWARM_MOCK_DEVELOPER_CMD; nil
	// reads the process environment. Neither control enters a child process.
	lookupEnv func(string) (string, bool)
}

func (m *MockRunner) Name() string {
	return "mock"
}

func (m *MockRunner) Available() (string, bool) {
	return "builtin:mock", true
}

func (m *MockRunner) BuildCommand(req RunRequest) (string, []string) {
	return "mock", []string{"--role", req.Role, "--mode", req.Mode, req.TaskPrompt}
}

func (m *MockRunner) Provenance(role string, readOnly bool) contract.RoleAttestation {
	return contract.RoleAttestation{
		Role:           role,
		Agent:          "mock",
		Harness:        "mock",
		HarnessVersion: "builtin",
		Model:          "default",
		Sandbox:        "mock",
	}
}

func (m *MockRunner) Run(ctx context.Context, req RunRequest) (*RunResult, error) {
	defer progress.ActivityFrom(ctx).Role(req.Role, "mock", time.Now())()
	started := time.Now()
	safe, err := safefs.Open(req.WorktreePath)
	if err != nil {
		return nil, err
	}
	defer safe.Close()
	active, err := safe.Sub(filepath.Join(".swarm", "active"), true, 0755)
	if err != nil {
		return nil, err
	}
	defer active.Close()

	wu, _ := workspace.LoadActiveWorkUnit(req.WorktreePath)
	title := "WorkUnit"
	objective := "Complete objective"
	var constraints, acceptance []string
	if wu != nil {
		title = wu.Title
		objective = wu.Objective
		constraints = wu.Constraints
		acceptance = wu.Acceptance
	}

	var output string
	switch req.Role {
	case "planner":
		var planSB strings.Builder
		planSB.WriteString(fmt.Sprintf("# Implementation Plan: %s\n\n", title))
		planSB.WriteString("## Context & Objective\n\n")
		planSB.WriteString(objective + "\n\n")
		planSB.WriteString("## Constraints Honored\n\n")
		for _, c := range constraints {
			planSB.WriteString("- " + c + "\n")
		}
		planSB.WriteString("\n## Planned File Changes\n\n")
		planSB.WriteString("1. Inspect existing CLI and domain packages.\n")
		planSB.WriteString("2. Implement the requested behavior in clean, self-contained Go files.\n")
		planSB.WriteString("3. Add unit tests verifying all acceptance criteria.\n")
		if extra := os.Getenv("SWARM_MOCK_PLAN_APPEND"); extra != "" {
			planSB.WriteString("\n" + extra + "\n")
		}

		if err := active.WriteFile("PLAN.md", []byte(planSB.String()), 0o644); err != nil {
			return nil, err
		}

		var testSB strings.Builder
		testSB.WriteString(fmt.Sprintf("# Test Plan: %s\n\n", title))
		testSB.WriteString("| Acceptance Criterion | Verification Command |\n| :--- | :--- |\n")
		for _, a := range acceptance {
			testSB.WriteString(fmt.Sprintf("| %s | `go test ./...` |\n", a))
		}
		if err := active.WriteFile("TEST_PLAN.md", []byte(testSB.String()), 0o644); err != nil {
			return nil, err
		}
		output = "Mock planner generated .swarm/active/PLAN.md and .swarm/active/TEST_PLAN.md"

	case "reviewer":
		verdict := m.ReviewVerdict
		if envV := getenvWith(m.lookupEnv, "SWARM_MOCK_VERDICT"); envV != "" {
			verdict = envV
		}
		if verdict == "" {
			verdict = "APPROVED"
		}
		reviewContent := fmt.Sprintf("VERDICT: %s\n\n## Plan Audit Summary\n\n- **Objective Alignment**: PASS\n- **Constraints Check**: PASS\n- **Test Plan Coverage**: PASS\n- **Protected Paths**: Unmodified\n", verdict)
		findings := `{"version":1,"findings":[]}`
		if verdict == "CHANGES_REQUESTED" {
			findings = `{"version":1,"findings":[{"id":"F1","blocking":true,"disposition":"open","criterion":"Mock plan completeness","trigger":"Run mock review with CHANGES_REQUESTED","expected":"A complete plan","actual":"Mock requests a plan revision","check":"Run the mock reviewer again after revising the plan"}]}`
		}
		// The deterministic mock carries the cumulative ledger through review rounds.
		if data, e := active.ReadFile("REVIEW_EVIDENCE.md", 8<<20); e == nil {
			prior := contract.PlanFindings{Version: 1, Findings: []contract.PlanFinding{}}
			rest := string(data)
			for {
				start := strings.Index(rest, contract.PlanFindingsStart)
				if start < 0 {
					break
				}
				rest = rest[start:]
				end := strings.Index(rest, contract.PlanFindingsEnd)
				if end < 0 {
					break
				}
				end += len(contract.PlanFindingsEnd)
				if r, e := contract.ParsePlanFindings(rest[:end]); e == nil {
					prior = r
				}
				rest = rest[end:]
			}
			if len(prior.Findings) > 0 {
				for i := range prior.Findings {
					if verdict == "APPROVED" && prior.Findings[i].Disposition == "open" {
						prior.Findings[i].Disposition = "resolved"
					}
				}
				if verdict == "CHANGES_REQUESTED" && prior.OpenBlockers() == "" {
					maxID := 0
					for _, f := range prior.Findings {
						n, _ := strconv.Atoi(strings.TrimPrefix(f.ID, "F"))
						if n > maxID {
							maxID = n
						}
					}
					var fresh contract.PlanFindings
					if json.Unmarshal([]byte(findings), &fresh) == nil && len(fresh.Findings) > 0 {
						f := fresh.Findings[0]
						f.ID = fmt.Sprintf("F%d", maxID+1)
						prior.Findings = append(prior.Findings, f)
					}
				}
				if b, e := json.Marshal(prior); e == nil {
					findings = string(b)
				}
			}
		}
		reviewContent += "\n" + contract.PlanFindingsStart + "\n" + findings + "\n" + contract.PlanFindingsEnd + "\n"
		reviewName := filepath.Join(".swarm", "active", "REVIEW.md")
		if req.ReadOnly {
			reviewName = filepath.Join(".swarm", "active-output", "REVIEW.md")
		}
		if err := safe.WriteFile(reviewName, []byte(reviewContent), 0644); err != nil {
			return nil, err
		}
		output = fmt.Sprintf("Mock reviewer generated .swarm/active/REVIEW.md with VERDICT: %s", verdict)

	case "developer":
		if strings.HasPrefix(req.TaskPrompt, "Write only .swarm/active/REBASE_PLAN.md.") {
			manifest, err := safe.ReadFile(".swarm/active/CONFLICTS.md", 1<<20)
			if err != nil {
				return nil, err
			}
			var plan strings.Builder
			for _, line := range strings.Split(string(manifest), "\n") {
				if !strings.HasPrefix(line, "## ") {
					continue
				}
				_, rest, ok := strings.Cut(line, "`")
				if !ok {
					continue
				}
				path, _, ok := strings.Cut(rest, "`")
				if !ok {
					continue
				}
				fmt.Fprintf(&plan, "## %s\nOurs: upstream changes.\nTheirs: approved PR changes.\nResolution: combine both sides.\nApproved behavior: preserve PLAN.md behavior.\n\n", path)
			}
			if err := safe.WriteFile(".swarm/active/REBASE_PLAN.md", []byte(plan.String()), 0644); err != nil {
				return nil, err
			}
			break
		}
		if customCmd := getenvWith(m.lookupEnv, "SWARM_MOCK_DEVELOPER_CMD"); customCmd != "" {
			c := exec.CommandContext(ctx, "sh", "-c", customCmd)
			c.Dir = req.WorktreePath
			out, err := c.CombinedOutput()
			if err != nil {
				return nil, fmt.Errorf("mock developer command failed: %w (%s)", err, string(out))
			}
			output = string(out)
		} else {
			// Produce a clean implementation note or requested change in the worktree so git commit has a real change
			implPath := filepath.Join(req.WorktreePath, "internal", "cli", "version.go")
			if _, err := os.Stat(filepath.Join(req.WorktreePath, "internal", "cli")); err == nil {
				if _, statErr := os.Stat(implPath); statErr != nil {
					versionCode := `package cli

import (
	"encoding/json"
	"fmt"
	"runtime"

	"github.com/spf13/cobra"
)

var Version = "0.1.0-dev"

func newVersionCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print SwarmOS version and build information",
		RunE: func(cmd *cobra.Command, args []string) error {
			info := map[string]string{
				"version": Version,
				"go":      runtime.Version(),
				"os":      runtime.GOOS,
				"arch":    runtime.GOARCH,
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(info)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "swarm version %s (%s %s/%s)\n", Version, info["go"], info["os"], info["arch"])
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output version info as JSON")
	return cmd
}
`
					if err := safe.WriteFile(filepath.Join("internal", "cli", "version.go"), []byte(versionCode), 0644); err != nil {
						return nil, err
					}
				}
			} else {
				// Fallback file in generic test repositories
				if err := safe.WriteFile("SWARM_IMPLEMENTED.md", []byte(fmt.Sprintf("# Implemented %s\n\n%s\n", title, objective)), 0644); err != nil {
					return nil, err
				}
			}
			output = "Mock developer implemented planned changes"
		}

	case "tester":
		output = "Mock tester completed verification"
	}

	_, args := m.BuildCommand(req)
	att := m.Provenance(req.Role, req.ReadOnly)
	if strings.TrimSpace(req.Model) != "" {
		att.Model = strings.TrimSpace(req.Model)
	}
	return &RunResult{
		Guidance: func() []string {
			if strings.TrimSpace(req.OperatorInstructions) != "" {
				return []string{req.OperatorInstructions}
			}
			return nil
		}(),
		Agent:       "mock",
		Role:        req.Role,
		Command:     append([]string{"mock"}, args...),
		ExitCode:    0,
		Output:      output,
		Attestation: att,
		Telemetry:   mockTelemetry(req.Role, started),
	}, nil
}

// mockTelemetry gives deterministic usage so workflows exercise both reported
// and unavailable values. It has no preflight or setup stage to measure.
func mockTelemetry(role string, started time.Time) *contract.RoleRunTelemetry {
	t := contract.NewRoleRunTelemetry(role, "mock", started)
	t.ElapsedMS = contract.Millis(time.Since(started))
	t.PreflightMS, t.SetupMS = contract.Count(0), contract.Count(0)
	t.InputTokens, t.OutputTokens, t.CachedInputTokens = contract.Count(1200), contract.Count(300), contract.Count(0)
	t.ToolCalls, t.RepeatedCommands = contract.Count(0), contract.Count(0)
	t.ActualModel = contract.Label("mock")
	t.UsageSource = contract.UsageSourceMock
	return t
}

func durationSince(start time.Time) *time.Duration {
	d := time.Since(start)
	return &d
}
