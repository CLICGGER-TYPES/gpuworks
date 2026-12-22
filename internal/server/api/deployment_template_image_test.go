package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/pkg/enginelog"
)

// templateImageFixture is a template whose spec neither patches its runtime
// nor ships assets, a node it fits, and a second vLLM image in the image
// catalog that the node can run.
func templateImageFixture(t *testing.T, name string) (*store.Store, *apiHandlers, store.InferenceModel, uint) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fixture := deploymentFlatFixture()
	fixture.ModelID = "acme/template-image"
	fixture.Specs[0].Name = "plain"
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{fixture}); err != nil {
		t.Fatal(err)
	}
	launchConfigNode(t, st, name+"-node")
	catalogImage(t, st, catalogOtherImage, "cuda", "13.0")
	template, err := st.InferenceModelByModelID(fixture.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	return st, &apiHandlers{d: Deps{Store: st}}, fixture, template.ID
}

const (
	catalogOtherImage = "gpuworks/gpuworks-runner:cuda13.0-vllm0.34.0-r1"
	offCatalogImage   = "registry.example/team/vllm:custom"
)

// The evaluate answer for a template run on another image than its own
// carries TEMPLATE_IMAGE_OVERRIDDEN with both images, whether the other image
// is in the image catalog or not; the catalog's own warning about an image it
// does not know stays beside it. The template's own image, named or left to
// the template, and a draft without a template get neither.
func TestEvaluateWarnsATemplateRunOnAnotherImage(t *testing.T) {
	_, h, fixture, templateID := templateImageFixture(t, "evaluate_template_image")
	own := fixture.Specs[0].Image
	evaluate := func(body string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("evaluate %s = %d %s", body, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	templated := func(image string) string {
		return evaluate(fmt.Sprintf(`{"template_id":%d,"template_spec_source":"upstream","template_spec_name":"plain","node_uuid":"evaluate_template_image-node","image":%q,"quick_params":{},"placement":{}}`, templateID, image))
	}
	overridden := func(image string) string {
		return `{"code":"TEMPLATE_IMAGE_OVERRIDDEN","params":{"image":"` + own + `","requested":"` + image + `"}}`
	}

	for _, image := range []string{"", own, "docker.io/" + own} {
		if got := templated(image); strings.Contains(got, "TEMPLATE_IMAGE_OVERRIDDEN") {
			t.Fatalf("evaluate on the template's image %q warned: %s", image, got)
		}
	}
	got := templated(catalogOtherImage)
	if !strings.Contains(got, overridden(catalogOtherImage)) || strings.Contains(got, "IMAGE_OVERRIDE_UNVERIFIED") || strings.Contains(got, "TEMPLATE_IMAGE_PINNED_BY_RUNTIME_PATCH") {
		t.Fatalf("evaluate on a catalog image = %s, want only TEMPLATE_IMAGE_OVERRIDDEN", got)
	}
	got = templated(offCatalogImage)
	if !strings.Contains(got, overridden(offCatalogImage)) || !strings.Contains(got, `{"code":"IMAGE_OVERRIDE_UNVERIFIED","params":{"image":"`+offCatalogImage+`"}}`) {
		t.Fatalf("evaluate on an image outside the catalog = %s, want TEMPLATE_IMAGE_OVERRIDDEN and IMAGE_OVERRIDE_UNVERIFIED", got)
	}

	model := automaticPlacementModel(t, h.d.Store)
	draft := evaluate(fmt.Sprintf(`{"model_id":%d,"engine":"vllm","node_uuid":"evaluate_template_image-node","image":%q,"quick_params":{},"placement":{}}`, model, offCatalogImage))
	if strings.Contains(draft, "TEMPLATE_IMAGE_OVERRIDDEN") {
		t.Fatalf("a draft without a template warned: %s", draft)
	}
}

// A deployment created on another image records the template's own image in
// its snapshot; one created on the template's image records none, the image
// being the template's.
func TestCreateRecordsTheTemplateImageOfAnOverride(t *testing.T) {
	st, h, fixture, templateID := templateImageFixture(t, "create_template_image")
	for i, image := range []string{catalogOtherImage, fixture.Specs[0].Image} {
		want := map[int]string{0: fixture.Specs[0].Image}[i]
		dep := createTemplateDeployment(t, h, map[string]any{
			"name": fmt.Sprintf("template-image-%d", i), "served_name": fmt.Sprintf("template-image-%d", i),
			"template_id": templateID, "template_spec_name": "plain", "node_uuid": "create_template_image-node", "image": image,
		})
		row, err := st.GetDeployment(dep.ID)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := deploy.DecodeCatalogSelection([]byte(row.CatalogSelectionSnapshot))
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.TemplateImage != want || snapshot.ValidatedImage() != fixture.Specs[0].Image {
			t.Fatalf("snapshot of a deployment on %s = template image %q validated %q, want %q and the template's", image, snapshot.TemplateImage, snapshot.ValidatedImage(), want)
		}
		if strings.Contains(row.CatalogSelectionSnapshot, `"template_image"`) != (want != "") {
			t.Fatalf("snapshot of a deployment on %s = %s", image, row.CatalogSelectionSnapshot)
		}
	}
}

// An instance whose engine refused a launch argument names, in that cause,
// the image the template's arguments were validated on when its deployment
// runs another image - on the instance read and on the replica's last
// failure. On the template's own image the cause names nothing more.
func TestArgsRefusedOffTheTemplateImageNameTheTemplateImage(t *testing.T) {
	st, h, fixture, templateID := templateImageFixture(t, "args_refused_template_image")
	node, err := st.NodeByUUID("args_refused_template_image-node")
	if err != nil {
		t.Fatal(err)
	}
	evidence := "vllm: error: unrecognized arguments: --long-prefill-token-threshold-adaptive"
	causes := enginelog.Classify("usage: vllm\n" + evidence + "\n")
	if len(causes) != 1 || causes[0].Code != enginelog.CodeEngineArgsUnrecognized {
		t.Fatalf("engine output classified as %+v", causes)
	}
	failed := func(depID uint, uuid string) dto.Instance {
		t.Helper()
		if _, err := st.CreateInstance(&store.Instance{UUID: uuid, DeploymentID: depID, NodeID: node.ID, State: proto.InstStarting}); err != nil {
			t.Fatal(err)
		}
		exit := 2
		failure := proto.RuntimeFailure{Code: proto.ErrorContainerExited, ExitCode: &exit,
			Causes: []proto.FailureCause{{Code: causes[0].Code, Evidence: causes[0].Lines()}}}
		if err := st.SetInstanceFailed(uuid, failure, "container exited (code 2): "+evidence); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.getInstance(rec, withURLParam(httptest.NewRequest(http.MethodGet, "/api/v1/instances/"+uuid, nil), "uuid", uuid))
		if rec.Code != http.StatusOK {
			t.Fatalf("instance %s = %d %s", uuid, rec.Code, rec.Body.String())
		}
		var out dto.Instance
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	causeJSON := func(in dto.Instance) string {
		t.Helper()
		raw, err := json.Marshal(in.RuntimeFailure.Params["causes"])
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	evidenceJSON, _ := json.Marshal([]string{evidence})

	other := createTemplateDeployment(t, h, map[string]any{
		"name": "args-refused-other", "served_name": "args-refused-other",
		"template_id": templateID, "template_spec_name": "plain", "node_uuid": "args_refused_template_image-node", "image": catalogOtherImage,
	})
	want := `[{"code":"ENGINE_ARGS_UNRECOGNIZED","message":"engine args unrecognized","params":{"evidence":` + string(evidenceJSON) + `,"template_image":"` + fixture.Specs[0].Image + `"}}]`
	if got := causeJSON(failed(other.ID, "args-refused-other")); got != want {
		t.Fatalf("causes on another image = %s, want %s", got, want)
	}

	own := createTemplateDeployment(t, h, map[string]any{
		"name": "args-refused-own", "served_name": "args-refused-own",
		"template_id": templateID, "template_spec_name": "plain", "node_uuid": "args_refused_template_image-node",
	})
	want = `[{"code":"ENGINE_ARGS_UNRECOGNIZED","message":"engine args unrecognized","params":{"evidence":` + string(evidenceJSON) + `}}]`
	if got := causeJSON(failed(own.ID, "args-refused-own")); got != want {
		t.Fatalf("causes on the template's image = %s, want %s", got, want)
	}
}

// A drain's feedback on the replica's failed replacement names the template
// image the same way: the replacement on the other node refused an argument
// while the deployment runs another image. On the template's own image it
// names nothing more.
func TestDrainFeedbackOffTheTemplateImageNamesTheTemplateImage(t *testing.T) {
	st, h, fixture, templateID := templateImageFixture(t, "drain_template_image")
	launchConfigNode(t, st, "drain_template_image-target")
	source, err := st.NodeByUUID("drain_template_image-node")
	if err != nil {
		t.Fatal(err)
	}
	target, err := st.NodeByUUID("drain_template_image-target")
	if err != nil {
		t.Fatal(err)
	}
	evidence := "vllm: error: unrecognized arguments: --long-prefill-token-threshold-adaptive"
	causes := enginelog.Classify("usage: vllm\n" + evidence + "\n")
	if len(causes) != 1 || causes[0].Code != enginelog.CodeEngineArgsUnrecognized {
		t.Fatalf("engine output classified as %+v", causes)
	}
	drained := func(depID uint, name string) string {
		t.Helper()
		draining, err := st.CreateInstance(&store.Instance{UUID: name + "-source", DeploymentID: depID, NodeID: source.ID, State: proto.InstRunning})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateInstance(&store.Instance{UUID: name + "-replacement", DeploymentID: depID, NodeID: target.ID, State: proto.InstStarting}); err != nil {
			t.Fatal(err)
		}
		exit := 2
		failure := proto.RuntimeFailure{Code: proto.ErrorContainerExited, ExitCode: &exit,
			Causes: []proto.FailureCause{{Code: causes[0].Code, Evidence: causes[0].Lines()}}}
		if err := st.SetInstanceFailed(name+"-replacement", failure, "container exited (code 2): "+evidence); err != nil {
			t.Fatal(err)
		}
		out, err := h.nodeReplicaList().DrainFeedback(depID, source.ID, *draining)
		if err != nil {
			t.Fatal(err)
		}
		if out.DrainFailure == nil {
			t.Fatalf("drain feedback of %s has no failure: %+v", name, out)
		}
		// The replica's wire bytes: causes keep dto.ProductMessage's field order.
		raw, err := json.Marshal(out.DrainFailure.Params["causes"])
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	evidenceJSON, _ := json.Marshal([]string{evidence})

	other := createTemplateDeployment(t, h, map[string]any{
		"name": "drain-other", "served_name": "drain-other",
		"template_id": templateID, "template_spec_name": "plain", "node_uuid": "drain_template_image-node", "image": catalogOtherImage,
	})
	want := `[{"code":"ENGINE_ARGS_UNRECOGNIZED","params":{"evidence":` + string(evidenceJSON) + `,"template_image":"` + fixture.Specs[0].Image + `"},"message":"engine args unrecognized"}]`
	if got := drained(other.ID, "drain-other"); got != want {
		t.Fatalf("drain causes on another image = %s, want %s", got, want)
	}

	own := createTemplateDeployment(t, h, map[string]any{
		"name": "drain-own", "served_name": "drain-own",
		"template_id": templateID, "template_spec_name": "plain", "node_uuid": "drain_template_image-node",
	})
	want = `[{"code":"ENGINE_ARGS_UNRECOGNIZED","params":{"evidence":` + string(evidenceJSON) + `},"message":"engine args unrecognized"}]`
	if got := drained(own.ID, "drain-own"); got != want {
		t.Fatalf("drain causes on the template's image = %s, want %s", got, want)
	}
}
