// The eval uses the production bundle compiler to reconstruct the full arm.
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/workspace"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: bundle REPO BASE OBJECTIVE_FILE")
		os.Exit(2)
	}
	task, err := os.ReadFile(os.Args[3])
	if err == nil {
		unit := &contract.WorkUnit{
			ID: "ISSUE-620", IssueNumber: 620, Title: "Preview decomposition waves",
			Objective: strings.TrimSpace(string(task)), Workflow: "feature", Gate: contract.GateAgent,
			Acceptance: []string{"The local preview reports waves and scheduling reasons without changing state."},
		}
		err = workspace.CompileHarnessBundleAt(os.Args[1], unit,
			&contract.WorkflowSpec{Name: "feature"}, nil, "developer", contract.GateAgent, os.Args[2])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
