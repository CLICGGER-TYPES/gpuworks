package api

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// sweepRequest is the query string and body a route needs to get past its
// parameter checks to its reads, and the row its path names where that is
// not the rig's row of that kind.
type sweepRequest struct{ path, query, body string }

// sweepLogo is the sweep model's logo, a file in the rig's logo directory.
const sweepLogo = "sweep.png"

// sweepFiles are the server's own files the read routes serve from, each
// under a temporary directory of the rig's: the benchmark artifacts, the
// model logos and the catalog packages.
type sweepFiles struct {
	artifacts, logos string
	packages         *packages.Store
}

func newSweepFiles(t *testing.T) sweepFiles {
	t.Helper()
	files := sweepFiles{artifacts: t.TempDir(), logos: t.TempDir()}
	if err := os.WriteFile(filepath.Join(files.logos, sweepLogo), []byte("\x89PNG\r\n\x1a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	if files.packages, err = packages.New(filepath.Join(t.TempDir(), "packages")); err != nil {
		t.Fatal(err)
	}
	return files
}

// wire gives the router the directories, as the server does.
func (f sweepFiles) wire(d *Deps) {
	d.Benchmarks = BenchmarkHooks{ArtifactDir: f.artifacts}
	d.ModelLogos = ModelLogoHooks{Dir: f.logos}
	d.CatalogPackages = f.packages
}

// seedRows adds, through the store's normal methods, the rows the read
// routes beyond the core ones look up: a benchmark point with its request
// detail on the server's disk, an inference template with a weight source,
// a catalog package, a network two nodes are on, and a Slurm cluster. It
// also records the query or body each such route needs.
func (r *sweepRig) seedRows(t *testing.T, files sweepFiles, node *store.Node, model *store.Model, run *store.BenchmarkRun) {
	t.Helper()
	st := r.st

	// The benchmark run's first point keeps its request detail.
	// A detail reference is the published name of the point's own file
	// (benchexec.DetailReferenceName); anything else answers as no detail.
	detailName := fmt.Sprintf("run-%d-point-1.jsonl.gz", run.ID)
	detail := filepath.Join(files.artifacts, detailName)
	out, err := os.Create(detail)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(out)
	if _, err := gz.Write([]byte(strings.ReplaceAll(timelineWireRecord, "RUN_ID", fmt.Sprint(run.ID)) + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: run.ID, Seq: 1, State: "done", DetailPath: detailName, Errors: 1}); err != nil {
		t.Fatal(err)
	}
	r.params["/points/{seq}"] = "/points/1"
	r.requests["GET /api/v1/benchmarks/{id}/report"] = sweepRequest{query: "format=md"}

	// An inference template whose spec names its weight sources.
	catalog := deploymentFlatFixture()
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{catalog}); err != nil {
		t.Fatal(err)
	}
	template, err := st.InferenceModelByModelID(catalog.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	r.params["/inference-templates/model/*"] = "/inference-templates/model/" + template.ModelID
	r.requests["GET /api/v1/inference-templates/weight-models"] = sweepRequest{query: url.Values{
		"template_id": {fmt.Sprint(template.ID)}, "spec_source": {template.Specs[0].Source}, "spec_name": {template.Specs[0].Name}}.Encode()}
	r.requests["GET /api/v1/inference-templates/yaml"] = sweepRequest{query: url.Values{"model_id": {template.ModelID}}.Encode()}
	r.requests["GET /api/v1/inference-templates/export"] = sweepRequest{query: url.Values{"model_id": {template.ModelID}}.Encode()}

	// A catalog package in the server's package store.
	packaged := inferencecatalog.InferenceModel{
		ModelID: "acme/sweep-package", Source: "user",
		Specs: []inferencecatalog.InferenceSpec{{
			Name: "sweep", Engine: "vllm", Image: "vllm:test",
			Weights: inferencecatalog.Weights{Quantization: "bf16", Sources: []inferencecatalog.WeightSource{{Provider: "huggingface", RepoID: "acme/sweep-package"}}},
			GPUs:    inferencecatalog.GPUSelector{Vendor: "nvidia"},
		}},
	}
	modelYAML, err := inferencecatalog.MarshalModelYAML(packaged)
	if err != nil {
		t.Fatal(err)
	}
	digest, _, err := files.packages.Put(fstest.MapFS{
		"manifest.yaml":                        {Data: []byte("schema_version: 1\npublished_at: 2026-08-31T00:00:00Z\nmodels: 1\nspecs: 1\n")},
		"models/acme/sweep-package/model.yaml": {Data: modelYAML},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.params["/export/{digest}"] = "/export/" + digest

	// A compute network that the sweep node and a second node are on.
	second, err := st.RegisterNode("sweep-node-2", store.HashToken("sweep-token-2"), "sweep-node-2")
	if err != nil {
		t.Fatal(err)
	}
	network, err := st.CreateNetwork(&store.Network{Name: "sweep-network", Type: "accelerator_rdma", Roles: `["compute"]`})
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range []*store.Node{node, second} {
		addr := fmt.Sprintf("10.9.0.%d", i+1)
		inv := proto.NetInventory{
			Interfaces:       []proto.NetInterface{{Name: "br0", Addrs: []string{addr + "/16"}}},
			Management:       &proto.ManagementAddress{Interface: "br0", IP: addr},
			AcceleratorPorts: []proto.AcceleratorPort{{Name: "npu0", IP: fmt.Sprintf("172.20.%d.1", i), Netmask: "255.255.0.0", State: "UP", SpeedGbps: 200}},
		}
		if err := st.UpdateNodeStatus(n.UUID, proto.NodeStatus{Network: &inv}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateNetworkAttachment(&store.NetworkAttachment{NetworkID: network.ID, NodeID: n.ID}); err != nil {
			t.Fatal(err)
		}
	}
	r.params["/networks/{id}"] = fmt.Sprintf("/networks/%d", network.ID)
	r.requests["GET /api/v1/networks/{id}/search"] = sweepRequest{query: "kind=nodes"}
	r.requests["POST /api/v1/networks/{id}/tests/estimate"] = sweepRequest{body: `{"scope":"all","kind":"tcp"}`}

	// A Slurm cluster.
	slurm, err := st.CreateSlurmCluster(store.SlurmCluster{Name: "sweep-slurm", ServerURL: "https://gpuworks.example",
		RunAs: store.SlurmDefaultRunAs, InstallDir: store.SlurmDefaultInstallDir, ScriptDir: store.SlurmDefaultScriptDir})
	if err != nil {
		t.Fatal(err)
	}
	r.params["/slurm/clusters/{uuid}"] = "/slurm/clusters/" + slurm.UUID

	// A deployment whose replicas span two nodes, the only kind whose units
	// are suggested.
	multinode, err := createDeployment(st, &store.Deployment{Name: "sweep-multinode", ModelID: model.ID, Engine: "vllm", NNodes: 2, Replicas: 1, Placement: `{"tp":1,"pp":2}`})
	if err != nil {
		t.Fatal(err)
	}
	r.requests["POST /api/v1/deployments/{id}/units/suggest"] = sweepRequest{path: fmt.Sprintf("/api/v1/deployments/%d/units/suggest", multinode.ID), body: `{"units":[]}`}

	// The rest need only their parameters.
	r.requests["GET /api/v1/models/presence"] = sweepRequest{query: fmt.Sprintf("ids=%d", model.ID)}
	r.requests["GET /api/v1/pull/metadata-sources"] = sweepRequest{query: "source=huggingface"}
	r.requests["GET /api/v1/scheduling/timeline"] = sweepRequest{query: "node=" + node.UUID}
	r.requests["POST /api/v1/kube/precheck"] = sweepRequest{body: `{"server_url":"https://gpuworks.example"}`}
	r.requests["GET /api/v1/entry-proof"] = sweepRequest{query: "nonce=0123456789abcdef0123456789abcdef"}
	r.requests["POST /api/v1/access-address/check"] = sweepRequest{body: `{"url":"https://gpuworks.example"}`}
	r.requests["POST /api/v1/server/outbound-policy/check"] = sweepRequest{body: `{"hosts":["127.0.0.1"]}`}
	r.requests["POST /api/v1/deployments/preflight"] = sweepRequest{body: fmt.Sprintf(`{"node_uuids":[%q,%q]}`, node.UUID, second.UUID)}
	r.requests["POST /api/v1/pull/source-rules/test"] = sweepRequest{body: fmt.Sprintf(`{"match":"https://huggingface.co","allow_upstream":true,"node_uuid":%q}`, node.UUID)}
	r.requests["POST /api/v1/storages/probe"] = sweepRequest{body: fmt.Sprintf(`{"type":"local","path":"/sweep","node_uuid":%q}`, node.UUID)}
	r.requests["GET /api/v1/monitor/series"] = sweepRequest{query: "metric=gpuworks_gpu_utilization&range=1h"}
	r.requests["GET /api/v1/metrics/query"] = sweepRequest{query: "metric=gpuworks_gpu_utilization&range=1h"}
	r.requests["GET /api/v1/logs/context"] = sweepRequest{query: "instance=sweep-instance&ts=1&id=1&before=5&after=5"}
	r.requests["GET /api/v1/monitor/deployments/{id}/signals"] = sweepRequest{query: "start=1"}
	// The node routes: the rig has no agent to answer them.
	r.requests["POST /api/v1/images/nodes/{uuid}/preview-archive-path"] = sweepRequest{body: `{"archive_path":"/sweep/image.tar"}`}
	r.requests["POST /api/v1/images/nodes/{uuid}/runtime-images/inspect"] = sweepRequest{body: `{"runtime":"docker","ref":"example.invalid/sweep:1","identity":"sha256:0"}`}
	r.requests["POST /api/v1/models/local/preview"] = sweepRequest{body: fmt.Sprintf(`{"node_uuid":%q,"path":"/sweep/model"}`, node.UUID)}
}

// seedOnlineCatalog points the online template routes at the channel the
// rig publishes its catalog on (newSweepRig), and the spec detail at one
// spec of that publication, read from its listing as the console reads it.
func (r *sweepRig) seedOnlineCatalog(t *testing.T, digest string) {
	t.Helper()
	r.params["/inference-templates/channels/{channel}"] = "/inference-templates/channels/nightly"
	rec := r.do(r.session, http.MethodGet, "/api/v1/inference-templates/channels/nightly", "")
	var listing dto.OnlineTemplates
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &listing) != nil || len(listing.Items) == 0 || listing.PackageDigest != digest {
		t.Fatalf("the published catalog's listing = %d %s", rec.Code, rec.Body)
	}
	r.requests["GET /api/v1/inference-templates/channels/{channel}/spec"] = sweepRequest{query: url.Values{
		"model_id": {listing.Items[0].ModelID}, "spec_name": {listing.Items[0].SpecName}, "package_digest": {digest}}.Encode()}
}
