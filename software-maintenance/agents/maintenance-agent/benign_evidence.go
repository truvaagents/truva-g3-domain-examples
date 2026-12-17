package main

import (
	"strings"

	"github.com/truvaagents/truva-g3/orchestration"
)

// The model judges consistency with the contract. The coordinator checks
// that this execution actually read pinned contract content and retrieved
// evidence for every observation, even if an unrelated operation failed.
func (agent *maintenanceAgent) hasBenignEvidence(refs []string, steps []orchestration.StepResult) bool {
	if len(refs) == 0 {
		return false
	}
	type contract struct{ revision, path string }
	var pinned []contract
	reads := make(map[contract]bool)
	observations := make(map[string]string)
	outcomes := make(map[string]bool)
	for _, step := range steps {
		if step.AgentName == "maintenance-source-tool" && step.Capability == "read_source_file" {
			raw, err := orchestration.SuccessfulToolData(step)
			var file struct {
				Repository string `json:"repository_id"`
				Revision   string `json:"revision_sha"`
				Path       string `json:"path"`
				Content    string `json:"content"`
			}
			// The source tool returns bounded slices. The model assesses whether
			// the returned wording covers the decision, including any exceptions.
			if err == nil && decodeCoordinatorPartialBytes(raw, &file) == nil &&
				file.Repository != "" && file.Repository == agent.profile.RepositoryID && strings.TrimSpace(file.Content) != "" {
				reads[contract{file.Revision, file.Path}] = true
			}
			continue
		}
		if step.AgentName != "maintenance-evidence-tool" {
			continue
		}
		raw, err := orchestration.SuccessfulToolData(step)
		if err != nil {
			continue
		}
		var data struct {
			serviceProfileResponse
			Observation struct {
				ID        string `json:"observation_id"`
				OrderID   string `json:"order_id"`
				Operation string `json:"operation"`
				Revision  string `json:"serving_revision"`
				Status    int    `json:"http_status"`
			}
			Reference *struct {
				ID string `json:"outcome_id"`
			} `json:"outcome_reference"`
			OutcomeID string `json:"outcome_id"`
			Request   struct {
				OrderID string `json:"order_id"`
			}
			Ledger *struct {
				Writes *int `json:"writes"`
			}
		}
		if decodeCoordinatorPartialBytes(raw, &data) != nil || data.ProfileID == "" || data.ProfileID != agent.profile.ServiceProfileID || data.ProfileVersion == "" || data.ProfileVersion != agent.profile.ExpectedServiceProfileVersion {
			continue
		}
		switch step.Capability {
		case "get_service_profile":
			pinned = nil
			for _, ref := range data.ContractReferences {
				if data.AssessmentReady && ref.Kind != "" && ref.Revision != "" && ref.Path != "" {
					pinned = append(pinned, contract{ref.Revision, ref.Path})
				}
			}
		case "get_service_evidence":
			obs := data.Observation
			delete(observations, obs.ID)
			if obs.ID == "" || obs.Operation == "" || obs.Revision == "" || obs.Status < 100 || obs.Status > 599 {
				continue
			}
			// A rejected request can carry its outcome in the observation
			// itself. Do not require a ledger lookup without a reference.
			if data.Reference == nil && obs.Status >= 400 {
				observations[obs.ID] = ""
			} else if data.Reference != nil && data.Reference.ID != "" && data.Reference.ID == obs.OrderID {
				observations[obs.ID] = data.Reference.ID
			}
		case "get_business_outcome":
			outcomes[data.OutcomeID] = data.Request.OrderID == data.OutcomeID && data.Ledger != nil && data.Ledger.Writes != nil
		}
	}
	for _, ref := range refs {
		id, ok := observations[ref]
		if !ok || (id != "" && !outcomes[id]) {
			return false
		}
	}
	for _, ref := range pinned {
		if reads[ref] {
			return true
		}
	}
	return false
}
