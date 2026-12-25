package deployment

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCheckPDSpec(t *testing.T) {
	pdOnly := templateSelection{Spec: &store.InferenceSpecRow{Name: "bf16-pd", PDMode: "vllm-nixl"}}
	ordinary := templateSelection{Spec: &store.InferenceSpecRow{Name: "bf16"}}
	nixl := &placement.Document{PD: &placement.PD{Mode: "vllm-nixl"}}
	other := &placement.Document{PD: &placement.PD{Mode: "sglang-mooncake"}}
	for _, c := range []struct {
		name      string
		selection templateSelection
		doc       *placement.Document
		code      string
	}{
		{"pd spec as pd", pdOnly, nixl, ""},
		{"pd spec as ordinary", pdOnly, nil, messages.ErrorPDSpecModeMismatch},
		{"pd spec in another mode", pdOnly, other, messages.ErrorPDSpecModeMismatch},
		{"ordinary spec as pd", ordinary, nixl, ""},
		{"ordinary spec as ordinary", ordinary, nil, ""},
		{"no template", templateSelection{}, nixl, ""},
	} {
		err := checkPDSpec(c.selection, c.doc)
		var product *messages.ProductError
		got := ""
		if errors.As(err, &product) {
			got = product.Code()
		}
		if got != c.code {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
}

// TestPlacementPDCallersPropagateDecodeErrors verifies that a malformed PD
// placement returns its decode error across placementPD callers instead of
// being silently treated as an ordinary non-PD deployment.
func TestPlacementPDCallersPropagateDecodeErrors(t *testing.T) {
	badPD := &placement.Document{
		PD: &placement.PD{
			Mode: "vllm-nixl",
			Roles: map[string]placement.Role{
				"prefill": {TP: 1, Units: []placement.Unit{{NodeUUID: "n1", GPUIndexes: []int{-1}}}},
				"decode":  {TP: 1, Units: []placement.Unit{{NodeUUID: "n2"}}},
			},
		},
	}
	assertPlacementNumberInvalid := func(t *testing.T, name string, err error) {
		t.Helper()
		var product *messages.ProductError
		if !errors.As(err, &product) || product.Code() != messages.ErrorPlacementNumberInvalid {
			t.Fatalf("%s: err = %v, want %s", name, err, messages.ErrorPlacementNumberInvalid)
		}
	}

	req := &dto.DeployRequest{Placement: badPD}
	if _, err := placementPD(req); err == nil {
		t.Fatal("placementPD swallowed invalid PD placement error")
	} else {
		assertPlacementNumberInvalid(t, "placementPD", err)
	}

	var svc Service
	if _, err := svc.preparePDDeployRequest(req, "vllm"); err == nil {
		t.Fatal("preparePDDeployRequest swallowed invalid PD placement error")
	} else {
		assertPlacementNumberInvalid(t, "preparePDDeployRequest", err)
	}

	autoReq := &dto.DeployRequest{PlacementMode: "auto", Placement: badPD}
	if _, err := svc.autoPlaceRequest(autoReq); err == nil {
		t.Fatal("autoPlaceRequest swallowed invalid PD placement error")
	} else {
		assertPlacementNumberInvalid(t, "autoPlaceRequest", err)
	}
	if _, err := leavesNodeToServer(autoReq); err == nil {
		t.Fatal("leavesNodeToServer swallowed invalid PD placement error")
	} else {
		assertPlacementNumberInvalid(t, "leavesNodeToServer", err)
	}
	if _, err := requestRequirements(req); err == nil {
		t.Fatal("requestRequirements swallowed invalid PD placement error")
	} else {
		assertPlacementNumberInvalid(t, "requestRequirements", err)
	}
	if err := svc.validateRequestNodes(req, nil); err == nil {
		t.Fatal("validateRequestNodes swallowed invalid PD placement error")
	} else {
		assertPlacementNumberInvalid(t, "validateRequestNodes", err)
	}
	cmdReq := &dto.DeployRequest{
		Placement:          badPD,
		ContainerOverrides: map[string]any{"command_mode": "manual", "cmd_display": "vllm serve /model"},
	}
	if err := checkManualCommandRanks(cmdReq); err == nil {
		t.Fatal("checkManualCommandRanks swallowed invalid PD placement error")
	} else {
		assertPlacementNumberInvalid(t, "checkManualCommandRanks", err)
	}
	editReq := &dto.DeployRequest{Image: "example/vllm:new", Placement: badPD}
	if _, err := svc.SettleEditedImageVendor(editReq, &store.Deployment{Image: "example/vllm:old", NNodes: 1}, nil); err == nil {
		t.Fatal("SettleEditedImageVendor swallowed invalid PD placement error")
	} else {
		assertPlacementNumberInvalid(t, "SettleEditedImageVendor", err)
	}

	modeReq := &dto.DeployRequest{Placement: badPD}
	defaultPlacementMode(modeReq)
	if modeReq.PlacementMode != "" {
		t.Fatalf("defaultPlacementMode mutated PlacementMode to %q on malformed PD placement", modeReq.PlacementMode)
	}
}
