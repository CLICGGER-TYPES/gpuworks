package app

import (
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// What a request changes of the launch is judged when the deployment is
// created: the evaluation shows it, the create asks for it, and an edit that
// makes the same change to a deployment without it is refused.
func TestCommunityDeploymentJudgesTheRequestsOwnLaunch(t *testing.T) {
	r, draft, _ := managedDraft(t, yamlFixture)
	off := false
	draft.PriorityScheduling = &off
	plain := r.checkedDraft(t, draft).CommunityCheck
	created := launched(t, r.deploymentWithKey(t, "deployments", draft, "plain", plain.Token, highIDs(plain)))
	for _, tc := range []struct {
		name, code, value string
		overrides         map[string]any
	}{
		{"loader variable", "code_loading_env", "LD_PRELOAD=/x.so", map[string]any{"env": map[string]any{"LD_PRELOAD": "/x.so"}}},
		{"download source", "download_source_env", "HF_ENDPOINT=https://mirror.example", map[string]any{"env": map[string]any{"HF_ENDPOINT": "https://mirror.example"}}},
		{"manual script", "manual_command", "exec vllm serve /model --port ${PORT}", map[string]any{"command_mode": "manual", "cmd_display": "exec vllm serve /model --port ${PORT}"}},
		{"command of the image", "manual_command", `["python3","-c","pass"]`, map[string]any{"command_mode": "image-entry", "cmd_display": `["python3","-c","pass"]`}},
		{"container option", "privileged_docker_args", "--user=1000", map[string]any{"docker_args": []any{"--user=1000"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := strings.ReplaceAll(tc.name, " ", "-")
			changed := draft
			changed.Name, changed.ServedName, changed.ContainerOverrides = "own-launch", "own-launch", tc.overrides
			check := r.checkedDraft(t, changed).CommunityCheck
			i := slices.IndexFunc(check.Risks, func(risk dto.CommunityRisk) bool {
				return risk.Code == tc.code && risk.Level == "high" && strings.Contains(risk.Value, tc.value)
			})
			if i < 0 {
				t.Fatalf("%s is not among the risks: %+v", tc.code, check.Risks)
			}
			var others []string
			for _, id := range strings.Split(highIDs(check), ",") {
				if id != check.Risks[i].ID {
					others = append(others, id)
				}
			}
			expectImport(t, r.deploymentWithKey(t, "deployments", changed, key, check.Token, strings.Join(others, ",")), 400, messages.ErrorCommunityRisks)
			accepted := launched(t, r.deploymentWithKey(t, "deployments", changed, key, check.Token, highIDs(check)))
			// Once accepted it is no obstacle to another change.
			if tc.name != "manual script" && tc.name != "command of the image" {
				r.tryEdit(t, accepted.ID, "", func(req *dto.DeployRequest) { req.QuickParams["max_model_len"] = 8192 })
			}
			requireImport(t, r.db.DB().Table("deployments").Where("id = ?", accepted.ID).Updates(map[string]any{"name": key, "served_name": key}).Error)
			r.tryEdit(t, created.ID, messages.ErrorDeploymentEditRisk, func(req *dto.DeployRequest) { req.ContainerOverrides = tc.overrides })
		})
	}
}

// A harmless argument beside an accepted risk is an ordinary edit; another
// risky one is not.
func TestCommunityDeploymentEditBesideAnAcceptedRisk(t *testing.T) {
	r, draft, _ := managedDraft(t, yamlFixture)
	draft.ContainerOverrides = map[string]any{"docker_args": []any{"--user=1000"}}
	check := r.checkedDraft(t, draft).CommunityCheck
	created := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	docker := func(args ...any) func(*dto.DeployRequest) {
		return func(req *dto.DeployRequest) { req.ContainerOverrides = map[string]any{"docker_args": args} }
	}
	r.tryEdit(t, created.ID, "", docker("--user=1000", "--label", "team=a"))
	r.tryEdit(t, created.ID, "", docker())
	r.tryEdit(t, created.ID, messages.ErrorDeploymentEditRisk, docker("--user=1000", "--sysctl", "net.ipv4.ip_unprivileged_port_start=0"))
}
