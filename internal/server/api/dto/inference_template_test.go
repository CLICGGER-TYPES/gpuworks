package dto

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestTemplateChannelWireRoundTrip(t *testing.T) {
	spec := OnlineTemplateSpec{ModelID: "org/model", SpecName: "tp2", Engine: "vllm", DisplayNameZHCN: "双卡", DisplayNameEN: "Two GPUs"}
	const item = `{"model_id":"org/model","spec_name":"tp2","engine":"vllm","display_name_zh_cn":"双卡","display_name_en":"Two GPUs"}`
	checkTemplateWire(t, TemplateChannels{Channels: []string{"release"}, DefaultChannel: "release"},
		`{"channels":["release"],"default_channel":"release"}`)
	checkTemplateWire(t, TemplateChannels{Channels: []string{"release", "nightly"}, DefaultChannel: "nightly"},
		`{"channels":["release","nightly"],"default_channel":"nightly"}`)
	checkTemplateWire(t, spec, item)
	checkTemplateWire(t, OnlineTemplateSpec{ModelID: "org/model", SpecName: "small", Engine: "vllm"},
		`{"model_id":"org/model","spec_name":"small","engine":"vllm"}`)
	checkTemplateWire(t, OnlineTemplates{Channel: "nightly", OnlineTemplateList: NewList([]OnlineTemplateSpec{spec}), CanImport: true, Version: "v2", PackageDigest: "digest"},
		`{"channel":"nightly","items":[`+item+`],"total":1,"can_import":true,"version":"v2","package_digest":"digest"}`)
	checkTemplateWire(t, OnlineTemplates{Channel: "release", OnlineTemplateList: NewList([]OnlineTemplateSpec{})},
		`{"channel":"release","items":[],"total":0,"can_import":false,"version":"","package_digest":""}`)
	checkTemplateWire(t, OnlineTemplateImported{Channel: "nightly", TemplateID: 7, SpecName: "tp2", Version: "v2"},
		`{"channel":"nightly","template_id":7,"spec_name":"tp2","version":"v2"}`)
}

func TestTemplateLayoutWireRoundTrip(t *testing.T) {
	template := InferenceTemplate{ID: 7, ModelID: "org/model", Source: "user", Specs: []InferenceSpecDTO{}}
	const model = `"id":7,"model_id":"org/model","source":"user","specs":[]`
	checkTemplateWire(t, template, `{`+model+`}`)
	template.CanExport, template.ExportSingleOnly = true, true
	checkTemplateWire(t, template, `{`+model+`,"can_export":true,"export_single_only":true}`)
	spec := InferenceSpecDTO{ID: 5, Source: "user", Name: "standard", Engine: "vllm", Image: "engine:v1", WeightSources: []WeightSource{}, GPUs: GPUPredicate{Vendor: "nvidia"}}
	const base = `"id":5,"source":"user","name":"standard","engine":"vllm","image":"engine:v1","weight_sources":[],"gpus":{"vendor":"nvidia"}`
	checkTemplateWire(t, spec, `{`+base+`}`)
	spec.CatalogChannel, spec.CatalogVersion = "nightly", "v2"
	spec.PDPolicy = &InferencePDPolicy{Fallback: "fail", KVLoadFailure: "recompute"}
	checkTemplateWire(t, spec, `{`+base+`,"catalog_channel":"nightly","catalog_version":"v2","pd_policy":{"fallback":"fail","kv_load_failure":"recompute"}}`)
	spec.PDPolicy = nil
	spec.CatalogChannel, spec.CatalogVersion = "", ""
	spec.MultiNode = &InferenceMultiNode{Nodes: 2, TP: 4, PP: 2, Replicas: 3}
	checkTemplateWire(t, spec, `{`+base+`,"multi_node":{"nodes":2,"tp":4,"pp":2,"replicas":3}}`)
	checkTemplateWire(t, InferenceMultiNode{Nodes: 2, TP: 1}, `{"nodes":2,"tp":1}`)
	checkTemplateWire(t, InferencePDPolicy{Fallback: "fail"}, `{"fallback":"fail"}`)
}

func checkTemplateWire[T any](t *testing.T, value T, literal string) {
	t.Helper()
	var decoded T
	if err := json.Unmarshal([]byte(literal), &decoded); err != nil || !reflect.DeepEqual(decoded, value) {
		t.Fatalf("%T decode %s: %+v, %v", value, literal, decoded, err)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var got, want map[string]any
	if json.Unmarshal(raw, &got) != nil || json.Unmarshal([]byte(literal), &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%T: got %s, want %s", value, raw, literal)
	}
}
