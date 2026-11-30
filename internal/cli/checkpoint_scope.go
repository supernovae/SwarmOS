package cli

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/supernovae/swarmos/internal/gitcredential"
	"github.com/supernovae/swarmos/internal/lease"
)

const (
	scopeUnavailable = "unavailable"
	scopeUnknown     = "unknown_declaration"
	scopeWithin      = "within_declaration"
	scopeExpanded    = "expanded"
)

type checkpointScope struct {
	BaseSHA      string   `json:"base_sha"`
	HeadSHA      string   `json:"head_sha"`
	Status       string   `json:"status"`
	Reason       string   `json:"reason,omitempty"`
	OutsidePaths []string `json:"outside_paths,omitempty"`
}

func unavailableCheckpointScope(base, head, reason string) checkpointScope {
	return checkpointScope{BaseSHA: base, HeadSHA: head, Status: scopeUnavailable, Reason: reason}
}

func verifyCheckpointCommit(ctx context.Context, root, sha string) bool {
	cmd, err := gitcredential.ObservationCommand(ctx, root, "rev-parse", "--verify", "--end-of-options", sha+"^{commit}")
	if err != nil {
		return false
	}
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == sha
}

func compareCheckpointScope(ctx context.Context, root, base, head string, expected []string) checkpointScope {
	if !verifyCheckpointCommit(ctx, root, base) {
		return unavailableCheckpointScope(base, head, "approved base commit could not be verified locally")
	}
	if !verifyCheckpointCommit(ctx, root, head) {
		return unavailableCheckpointScope(base, head, "checkpoint commit could not be verified locally")
	}

	cmd, err := gitcredential.ObservationCommand(ctx, root, "diff", "--no-ext-diff", "--no-textconv", "--no-renames",
		"--ignore-submodules=none", "--name-only", "-z", base, head, "--")
	if err != nil {
		return unavailableCheckpointScope(base, head, "checkpoint tree comparison could not be run")
	}
	out, err := cmd.Output()
	if err != nil {
		return unavailableCheckpointScope(base, head, "checkpoint trees could not be compared locally")
	}

	result := checkpointScope{BaseSHA: base, HeadSHA: head, Status: scopeWithin}
	outside := make(map[string]struct{})
	for paths := string(out); paths != ""; {
		path, rest, complete := strings.Cut(paths, "\x00")
		if !complete || path == "" {
			return unavailableCheckpointScope(base, head, "checkpoint path output was incomplete")
		}
		paths = rest
		if len(expected) != 0 && !checkpointPathDeclared(path, expected) {
			outside[path] = struct{}{}
		}
	}
	if len(expected) == 0 {
		result.Status = scopeUnknown
	} else if len(outside) != 0 {
		result.Status = scopeExpanded
		for path := range outside {
			result.OutsidePaths = append(result.OutsidePaths, path)
		}
		sort.Strings(result.OutsidePaths)
	}
	return result
}

func checkpointPathDeclared(path string, expected []string) bool {
	for _, declared := range expected {
		if path == declared || strings.HasPrefix(path, declared+"/") {
			return true
		}
	}
	return false
}

func (s checkpointScope) summary(quote func(string) string) string {
	label := "within declaration"
	switch s.Status {
	case scopeExpanded:
		label = "expanded beyond declared writes"
	case scopeUnknown:
		label = "unknown declaration"
	case scopeUnavailable:
		label = "unavailable"
	}
	text := fmt.Sprintf("Checkpoint scope (checkpoint only): %s (approved base %s, checkpoint %s)", label, quote(s.BaseSHA), quote(s.HeadSHA))
	if s.Reason != "" {
		text += " — " + s.Reason
	}
	return text + "\n"
}

func (s checkpointScope) text() string {
	var b strings.Builder
	b.WriteString(s.summary(strconv.QuoteToASCII))
	for _, path := range s.OutsidePaths {
		fmt.Fprintf(&b, "  - %s\n", strconv.QuoteToASCII(path))
	}
	return b.String()
}

func (s checkpointScope) description() string {
	text := "\n" + s.summary(quoteMarkdownPath)
	if len(s.OutsidePaths) == 0 {
		return text
	}
	var paths strings.Builder
	for _, path := range s.OutsidePaths {
		fmt.Fprintf(&paths, "- %s\n", quoteMarkdownPath(path))
	}
	return text + "\n" + lease.DescriptionSlot(paths.String())
}

// composeIssueDescription gives required evidence and preserved prose priority
// over the checkpoint advisory at both stages of draft publication.
func composeIssueDescription(body, section, note, stateRef string, issue int, scope *checkpointScope) (string, error) {
	note = lease.DescriptionText(note)
	if scope != nil {
		composed, err := lease.ComposePRDescription(body, "issue-description", section+scope.description()+note, stateRef, issue)
		if err == nil {
			return composed, nil
		}
		if len(scope.OutsidePaths) > 0 {
			composed, err = lease.ComposePRDescription(body, "issue-description", section+"\n"+scope.summary(quoteMarkdownPath)+note, stateRef, issue)
			if err == nil {
				return composed, nil
			}
		}
	}
	return lease.ComposePRDescription(body, "issue-description", section+note, stateRef, issue)
}
