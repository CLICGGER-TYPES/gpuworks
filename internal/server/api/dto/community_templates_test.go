package dto

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestCommunityCopyWireContract(t *testing.T) {
	const raw = `{"can_deploy":false,"hub":"flitai","plan_id":"P1","release_id":"R12","publisher_id":"lin","source":"community","model_key":"qwen/8b","spec_name":"h20","version":"v1.0","manifest_sha":"manifest","file_sha":"file","template_id":42,"local_spec_name":"gwc-local","copy_id":"copy","revision":2}`
	var copy CommunityCopy
	if err := json.Unmarshal([]byte(raw), &copy); err != nil || copy.TemplateID != 42 || copy.LocalSpecName != "gwc-local" || copy.SpecName != "h20" {
		t.Fatal("lost local or original identity", err)
	}
	if out, err := json.Marshal(copy); err != nil || string(out) != raw {
		t.Fatalf("copy: %s, %v", out, err)
	}
}

func TestCommunityCopyDeploymentPermission(t *testing.T) {
	for raw, allowed := range map[string]bool{`{}`: false, `{"can_deploy":false}`: false, `{"can_deploy":true}`: true} {
		var copy CommunityCopy
		if err := json.Unmarshal([]byte(raw), &copy); err != nil || copy.CanDeploy != allowed {
			t.Fatalf("decode %s: %v, %v", raw, copy.CanDeploy, err)
		}
		data, err := json.Marshal(copy)
		var wire struct {
			Allowed *bool `json:"can_deploy"`
		}
		if err != nil || json.Unmarshal(data, &wire) != nil || wire.Allowed == nil || *wire.Allowed != allowed {
			t.Fatalf("expected explicit permission on wire: %s", data)
		}
	}
}

func TestCommunityImportWireContract(t *testing.T) {
	for _, raw := range []string{
		`{"preview_token":"preview-first","expected_local_release_id":null,"accepted_risk_ids":[],"intent":"import_only"}`,
		`{"preview_token":"preview-upgrade","expected_local_release_id":"R20","accepted_risk_ids":["risk-a"],"intent":"configure"}`,
	} {
		var request CommunityImport
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(request)
		if err != nil || string(encoded) != raw {
			t.Fatalf("import round trip: %s, %v", encoded, err)
		}
	}

	p := CommunityPreview{
		CommunityPlan: CommunityPlan{CommunityRelease: CommunityRelease{Hub: "flitai", PlanID: "P1", ReleaseID: "R12"}, PublisherID: "lin", Source: "community", ModelKey: "qwen/8b", SpecName: "h20", Version: "v1.0", ManifestSHA: "manifest", FileSHA: "file"},
		Format:        "yaml", Image: "runner:v1", Weights: "huggingface:Qwen/8B", Files: []CommunityFile{{Path: "model.yaml", Size: 12, SHA256: "abc"}}, RevocationsStale: true,
		PreviewToken: "preview-first",
		Diff:         []CommunityDifference{},
		Risks:        []CommunityRisk{},
		Blockers:     []string{"WEIGHTS_MISSING"},
		CanImport:    true,
	}
	got, err := json.Marshal(p)
	const want = `{"hub":"flitai","plan_id":"P1","release_id":"R12","publisher_id":"lin","source":"community","model_key":"qwen/8b","spec_name":"h20","version":"v1.0","manifest_sha":"manifest","file_sha":"file","format":"yaml","image":"runner:v1","weights":"huggingface:Qwen/8B","files":[{"path":"model.yaml","size":12,"sha256":"abc"}],"last_verified_at":null,"revocations_stale":true,"expires_at":"0001-01-01T00:00:00Z","preview_token":"preview-first","expected_local_release_id":null,"diff":[],"risks":[],"blockers":["WEIGHTS_MISSING"],"can_import":true,"can_deploy":false}`
	if err != nil || string(got) != want {
		t.Fatalf("preview: %s, %v", got, err)
	}
}

func TestCommunityCheckWireContract(t *testing.T) {
	const raw = `{"hub":"flitai","plan_id":"P2","release_id":"R20","token":"opaque","source":"community","effective_config_sha":"sha256:abc","risks":[{"id":"risk-a","level":"high","code":"pre_start_script","field_path":"spec.pre_start_script","value":"echo ready"}]}`
	var resp EvaluateResponse
	if err := json.Unmarshal([]byte(`{"ok":true,"community_check":`+raw+`}`), &resp); err != nil || resp.CommunityCheck == nil || resp.CommunityCheck.ReleaseID != "R20" {
		t.Fatal("missing managed check", err)
	}
	encoded, err := json.Marshal(resp)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(encoded, &fields) != nil || string(fields["community_check"]) != raw {
		t.Fatal("invalid community_check encoding", err)
	}
	encoded, err = json.Marshal(EvaluateResponse{OK: true})
	fields = nil
	if err != nil || json.Unmarshal(encoded, &fields) != nil || fields["community_check"] != nil {
		t.Fatal("native evaluation changed")
	}
	var draft DeployRequest
	if err = json.Unmarshal([]byte(`{"community_confirmation":{"Token":"injected"},"CommunityConfirmation":{"Token":"injected"},"community_check":`+raw+`}`), &draft); err != nil || draft.CommunityConfirmation != nil {
		t.Fatal("body injected confirmation")
	}
	draft.CommunityConfirmation = &CommunityConfirmation{Token: "private"}
	encoded, err = json.Marshal(draft)
	if err != nil || bytes.Contains(encoded, []byte("private")) {
		t.Fatal("confirmation leaked into draft")
	}
}
