package app

import (
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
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
		{"command of the image", "manual_command", `python3 -c pass`, map[string]any{"command_mode": "image-entry", "cmd_display": `["python3","-c","pass"]`}},
		{"host directory", "host_mount", "/srv/patch -> /opt/patch", map[string]any{"extra_mounts": []any{map[string]any{"host_path": "/srv/patch", "container_path": "/opt/patch"}}}},
		{"container option", "privileged_docker_args", "--user=1000", map[string]any{"docker_args": []any{"--user=1000"}}},
		{"unlisted container option", "docker_option", "--ulimit=nofile=1024", map[string]any{"docker_args": []any{"--ulimit", "nofile=1024"}}},
		{"health command", "docker_option", "--health-cmd=touch /tmp/x", map[string]any{"docker_args": []any{"--health-cmd", "touch /tmp/x"}}},
		{"working directory", "docker_option", "--workdir=/model", map[string]any{"docker_args": []any{"-w", "/model"}}},
		{"remote log", "docker_option", "--log-opt=syslog-address=tcp://collector.example:514", map[string]any{"docker_args": []any{"--log-opt", "syslog-address=tcp://collector.example:514"}}},
		{"name server", "docker_option", "--dns=192.0.2.1", map[string]any{"docker_args": []any{"--dns=192.0.2.1"}}},
		{"arguments of an own entrypoint", "manual_command", "python3 /opt/app/serve.py", map[string]any{"entrypoint_display": `["python3"]`, "cmd_display": `["/opt/app/serve.py"]`}},
		{"model path", "model_mount", "/opt/engine/plugins", map[string]any{"model_mount_path": "/opt/engine/plugins"}},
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
			if tc.code != "manual_command" {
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

// The weights of a mounted model are weights of the launch: with remote code
// on, a repository of an unknown publisher is a risk to a create and an edit,
// although the template's own weights are trusted.
func TestCommunityDeploymentJudgesMountedModels(t *testing.T) {
	r, draft, _ := managedDraft(t, packageFixture)
	draft.QuickParams["trust_remote_code"] = true
	remoteCode := func(check *dto.CommunityCheck) (id string) {
		for _, risk := range check.Risks {
			if risk.Code == "trust_remote_code" {
				if risk.Level != "high" || !strings.Contains(risk.Value, "other/wrong") {
					t.Fatalf("unexpected risk %+v", risk)
				}
				id = risk.ID
			}
		}
		return id
	}
	plain := r.checkedDraft(t, draft).CommunityCheck
	if remoteCode(plain) != "" {
		t.Fatalf("the template's trusted weights are a risk: %+v", plain.Risks)
	}
	created := launched(t, r.deploymentWithKey(t, "deployments", draft, "plain", plain.Token, highIDs(plain)))

	var other store.Model
	requireImport(t, r.db.DB().Where("source_id = ?", "other/wrong").First(&other).Error)
	mounted := map[string]any{"extra_mounts": []any{map[string]any{"model_id": other.ID, "container_path": "/draft"}}}
	changed := draft
	changed.Name, changed.ServedName, changed.ContainerOverrides = "mounted", "mounted", mounted
	check := r.checkedDraft(t, changed).CommunityCheck
	id := remoteCode(check)
	if id == "" {
		t.Fatalf("the mounted model is not among the risks: %+v", check.Risks)
	}
	expectImport(t, r.deploymentWithKey(t, "deployments", changed, "mounted", check.Token, highIDs(plain)), 400, messages.ErrorCommunityRisks)
	accepted := launched(t, r.deploymentWithKey(t, "deployments", changed, "mounted", check.Token, highIDs(check)))
	r.tryEdit(t, accepted.ID, "", func(req *dto.DeployRequest) { req.QuickParams["max_model_len"] = 4096 })
	requireImport(t, r.db.DB().Table("deployments").Where("id = ?", accepted.ID).Updates(map[string]any{"name": "a", "served_name": "a"}).Error)
	r.tryEdit(t, created.ID, messages.ErrorDeploymentEditRisk, func(req *dto.DeployRequest) { req.ContainerOverrides = mounted })
}

// Where a mounted model lands decides whether its files can stand in for the
// engine's: outside the model directories an unknown publisher's is a risk
// without remote code too. At a model path it is none, and a known
// publisher's never is.
func TestCommunityDeploymentJudgesWhereAModelIsMounted(t *testing.T) {
	r, draft, _ := managedDraft(t, packageFixture)
	plain := r.checkedDraft(t, draft).CommunityCheck
	created := launched(t, r.deploymentWithKey(t, "deployments", draft, "plain", plain.Token, highIDs(plain)))
	const engine = "/usr/local/lib/python3.12/site-packages/vllm"
	for _, tc := range []struct {
		repo, path string
		risk       bool
	}{{"other/wrong", engine, true}, {"other/wrong", "/draft", false}, {"other/wrong", "/models/draft", false}, {"Qwen/Qwen3-8B", engine, false}} {
		var model store.Model
		requireImport(t, r.db.DB().Where("source_id = ?", tc.repo).First(&model).Error)
		changed := draft
		changed.Name, changed.ServedName = "mounted", "mounted"
		changed.ContainerOverrides = map[string]any{"extra_mounts": []any{map[string]any{"model_id": model.ID, "container_path": tc.path}}}
		check := r.checkedDraft(t, changed).CommunityCheck
		shown := slices.ContainsFunc(check.Risks, func(risk dto.CommunityRisk) bool {
			return risk.Code == "model_mount" && risk.Level == "high" && strings.Contains(risk.Value, tc.repo) && strings.Contains(risk.Value, tc.path)
		})
		if shown != tc.risk {
			t.Errorf("%s at %s: risk shown %t, want %t: %+v", tc.repo, tc.path, shown, tc.risk, check.Risks)
		}
		want := ""
		if tc.risk {
			want = messages.ErrorDeploymentEditRisk
		}
		r.tryEdit(t, created.ID, want, func(req *dto.DeployRequest) { req.ContainerOverrides = changed.ContainerOverrides })
	}
}
