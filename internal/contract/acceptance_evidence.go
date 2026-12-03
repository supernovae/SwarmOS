package contract

import (
	"encoding/json"
	"fmt"
)

const (
	AcceptanceEvidenceStart = "<!-- swarm:acceptance-evidence:start -->"
	AcceptanceEvidenceEnd   = "<!-- swarm:acceptance-evidence:end -->"
)

type AcceptanceStatus string

const (
	AcceptanceMet      AcceptanceStatus = "met"
	AcceptanceUnmet    AcceptanceStatus = "unmet"
	AcceptanceExternal AcceptanceStatus = "external"
)

// AcceptanceEvidenceEntry identifies a criterion from the approved WorkUnit.
type AcceptanceEvidenceEntry struct {
	Index     int              `json:"index"`
	Criterion string           `json:"criterion"`
	Status    AcceptanceStatus `json:"status"`
	Evidence  string           `json:"evidence,omitempty"`
	Reason    string           `json:"reason,omitempty"`
}

// AcceptanceEvidenceTemplate prepopulates the identity of each criterion.
// It starts every criterion at unmet until the tester supplies evidence.
func AcceptanceEvidenceTemplate(criteria []string) []byte {
	template := struct {
		Version  int                       `json:"version"`
		Criteria []AcceptanceEvidenceEntry `json:"criteria"`
	}{Version: 1, Criteria: make([]AcceptanceEvidenceEntry, len(criteria))}
	for i, criterion := range criteria {
		template.Criteria[i] = AcceptanceEvidenceEntry{Index: i + 1, Criterion: criterion, Status: AcceptanceUnmet}
	}
	body, _ := json.Marshal(template)
	return fmt.Appendf(nil, "%s\n%s\n%s\n", AcceptanceEvidenceStart, body, AcceptanceEvidenceEnd)
}
