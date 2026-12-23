package deployment

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

const (
	sourcesImage = "vllm/vllm-openai:v0.10.1"
	oldSource    = "quay.io/old/vllm-openai:v0.10.1"
	newSource    = "quay.io/new/vllm-openai:v0.10.1"
	otherSource  = "swr.example/vllm/vllm-openai:v0.10.1"
)

// sourcesDeployment is a deployment created from template 7's spec on the
// spec's image, its snapshot recording sources.
func sourcesDeployment(sources ...string) *store.Deployment {
	snapshot, _ := json.Marshal(map[string]any{
		"template_id": 7, "spec_source": "user", "spec_name": "general", "image": sourcesImage, "image_sources": sources,
	})
	return &store.Deployment{
		Name: "chat", ServedName: "chat", Engine: "vllm", Image: sourcesImage, State: store.DeployActive,
		TemplateID: 7, TemplateSpecSource: "user", TemplateSpecName: "general", CatalogSelectionSnapshot: string(snapshot),
	}
}

func specSources(sources ...string) string {
	if len(sources) == 0 {
		return ""
	}
	encoded, _ := json.Marshal(sources)
	return string(encoded)
}

// A deployment's sources are out of date exactly when it runs the spec's
// image now and its snapshot names other sources than the spec does now, in
// order and as references; nothing else is compared (ADR 0038, 2026-12-09
// amendment).
func TestImageSourcesOutdatedComparesTheSnapshotWithTheSpecNow(t *testing.T) {
	onImage := func(sources ...string) store.TemplateSpecImage {
		return store.TemplateSpecImage{Image: sourcesImage, ImageSources: specSources(sources...)}
	}
	otherImage := sourcesDeployment(oldSource)
	otherImage.Image = "registry.example/mine/vllm:custom"
	recordedForAnotherImage := sourcesDeployment(oldSource)
	recordedForAnotherImage.Image = "vllm/vllm-openai:v0.11.0"
	deleting := sourcesDeployment(oldSource)
	deleting.State = store.DeployDeleting
	noTemplate := sourcesDeployment(oldSource)
	noTemplate.CatalogSelectionSnapshot = `{"spec_name":"general","image":"vllm/vllm-openai:v0.10.1","image_sources":["quay.io/old/vllm-openai:v0.10.1"]}`
	for _, tc := range []struct {
		name    string
		dep     *store.Deployment
		current store.TemplateSpecImage
		found   bool
		want    bool
	}{
		{"same sources", sourcesDeployment(oldSource, otherSource), onImage(oldSource, otherSource), true, false},
		{"the same references spelled otherwise", sourcesDeployment("vllm/vllm-openai:v0.10.1"), onImage("docker.io/vllm/vllm-openai:v0.10.1"), true, false},
		{"a source replaced", sourcesDeployment(oldSource), onImage(newSource), true, true},
		{"the pull order changed", sourcesDeployment(oldSource, otherSource), onImage(otherSource, oldSource), true, true},
		{"a source added", sourcesDeployment(oldSource), onImage(oldSource, otherSource), true, true},
		{"the spec dropped its sources", sourcesDeployment(oldSource), onImage(), true, true},
		{"the spec declares sources the snapshot has none of", sourcesDeployment(), onImage(newSource), true, true},
		{"neither has sources", sourcesDeployment(), onImage(), true, false},
		{"the spec is gone", sourcesDeployment(oldSource), store.TemplateSpecImage{}, false, false},
		{"the spec moved to another image", sourcesDeployment(oldSource), store.TemplateSpecImage{Image: "vllm/vllm-openai:v0.11.0", ImageSources: specSources(newSource)}, true, false},
		{"the deployment runs another image", otherImage, onImage(newSource), true, false},
		{"the deployment and the spec moved to an image the snapshot does not record", recordedForAnotherImage, store.TemplateSpecImage{Image: "vllm/vllm-openai:v0.11.0", ImageSources: specSources(newSource)}, true, false},
		{"the deployment is being deleted", deleting, onImage(newSource), true, false},
		{"a snapshot from no template", noTemplate, onImage(newSource), true, false},
		{"no snapshot", &store.Deployment{Image: sourcesImage, TemplateID: 7, TemplateSpecName: "general"}, onImage(newSource), true, false},
		{"undecodable spec sources", sourcesDeployment(oldSource), store.TemplateSpecImage{Image: sourcesImage, ImageSources: "not json"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ImageSourcesOutdated(tc.dep, tc.current, tc.found); got != tc.want {
				t.Fatalf("ImageSourcesOutdated = %v, want %v", got, tc.want)
			}
		})
	}
}

// sourcesFixture is a deployment created from a user template whose spec
// declares newSource now, while the deployment's snapshot still records
// oldSource.
func sourcesFixture(t *testing.T) (*Service, *store.Store, *store.Deployment) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.ImportUserInferenceCatalog([]store.InferenceModel{{ModelID: "org/chat", Source: "user", Specs: []store.InferenceSpecRow{{
		Name: "general", Engine: "vllm", Image: sourcesImage, ImageSources: specSources(newSource), Quantization: "bf16",
		WeightSources: `[]`, GPUs: `{}`, Args: `[]`, Env: `{}`,
	}}}}, false); err != nil {
		t.Fatal(err)
	}
	template, err := st.InferenceModelByModelID("org/chat")
	if err != nil {
		t.Fatal(err)
	}
	dep := sourcesDeployment(oldSource)
	dep.TemplateID = template.ID
	dep.CatalogSelectionSnapshot = `{"extra_args":["--dtype","bfloat16"],"image":"vllm/vllm-openai:v0.10.1","image_sources":["quay.io/old/vllm-openai:v0.10.1"],"spec_name":"general","spec_source":"user","template_id":` +
		jsonUint(template.ID) + `}`
	created, err := createDeployment(st, dep)
	if err != nil {
		t.Fatal(err)
	}
	return New(Deps{Store: st}), st, created
}

// A refresh writes the spec's current sources into the snapshot and leaves
// every other byte of it, and the deployment's image, as they were; a second
// refresh has nothing to do and is refused with a code.
func TestRefreshImageSourcesTakesTheSpecsCurrentSources(t *testing.T) {
	svc, st, dep := sourcesFixture(t)
	key, _ := TemplateSpecKeyOf(dep)
	specs, err := st.TemplateSpecImages([]store.TemplateSpecKey{key})
	if err != nil {
		t.Fatal(err)
	}
	if current, found := specs[key]; !ImageSourcesOutdated(dep, current, found) {
		t.Fatalf("fixture: sources not outdated (spec %+v, found %v)", current, found)
	}

	refreshed, err := svc.RefreshImageSources(t.Context(), testCaller, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refreshed.Before, []string{oldSource}) || !slices.Equal(refreshed.After, []string{newSource}) {
		t.Fatalf("before %v after %v", refreshed.Before, refreshed.After)
	}
	stored, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"extra_args":["--dtype","bfloat16"],"image":"vllm/vllm-openai:v0.10.1","image_sources":["quay.io/new/vllm-openai:v0.10.1"],"spec_name":"general","spec_source":"user","template_id":` + jsonUint(dep.TemplateID) + `}`
	if stored.CatalogSelectionSnapshot != want || refreshed.Deployment.CatalogSelectionSnapshot != want {
		t.Fatalf("snapshot = %s\nwant       %s", stored.CatalogSelectionSnapshot, want)
	}
	if stored.Image != dep.Image || stored.ExtraArgs != dep.ExtraArgs || stored.TemplateDeviated != dep.TemplateDeviated {
		t.Fatalf("the refresh changed more than the sources: %+v", stored)
	}
	specs, err = st.TemplateSpecImages([]store.TemplateSpecKey{key})
	if err != nil {
		t.Fatal(err)
	}
	if current, found := specs[key]; ImageSourcesOutdated(stored, current, found) {
		t.Fatal("still outdated after the refresh")
	}

	_, err = svc.RefreshImageSources(t.Context(), testCaller, dep.ID)
	assertSourcesCurrent(t, err)
}

// A deployment with nothing to refresh is a conflict with its code, one of
// another tenant is not found, and a caller that names no account is the
// server's own failure.
func TestRefreshImageSourcesRefusals(t *testing.T) {
	svc, st, _ := sourcesFixture(t)
	plain, err := createDeployment(st, &store.Deployment{Name: "plain", ServedName: "plain", Engine: "vllm", Image: sourcesImage, State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RefreshImageSources(t.Context(), testCaller, plain.ID)
	assertSourcesCurrent(t, err)

	other := Caller{Tenant: store.DefaultTenantID + 1, Account: 1}
	if _, err := svc.RefreshImageSources(t.Context(), other, plain.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("another tenant's deployment: err = %v, want ErrNotFound", err)
	}
	if _, err := svc.RefreshImageSources(t.Context(), Caller{}, plain.ID); err == nil || KindOf(err) != KindInternal {
		t.Fatalf("no caller: err = %v (kind %v), want internal", err, KindOf(err))
	}
}

// A deployment being deleted takes no refresh, though its sources are out of
// date, and its snapshot stays as it was.
func TestRefreshImageSourcesRefusesADeploymentBeingDeleted(t *testing.T) {
	svc, st, dep := sourcesFixture(t)
	if err := st.SetDeploymentState(dep.ID, store.DeployDeleting); err != nil {
		t.Fatal(err)
	}
	_, err := svc.RefreshImageSources(t.Context(), testCaller, dep.ID)
	var pe *messages.ProductError
	if KindOf(err) != KindConflict || !errors.As(err, &pe) || pe.Code() != messages.ErrorDeploymentDeleting {
		t.Fatalf("err = %v (kind %v), want a conflict with %s", err, KindOf(err), messages.ErrorDeploymentDeleting)
	}
	stored, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CatalogSelectionSnapshot != dep.CatalogSelectionSnapshot {
		t.Fatalf("snapshot = %s, want it unchanged", stored.CatalogSelectionSnapshot)
	}
}

// interveneBeforeSnapshotWrites runs another write of the deployment's
// snapshot just before each of the refresh's conditional writes, the first
// times of them: the conditional write then finds a snapshot other than the
// one it read. It returns how many conditional writes ran.
func interveneBeforeSnapshotWrites(t *testing.T, st *store.Store, id uint, snapshots ...string) *int {
	t.Helper()
	var writes []func(*gorm.DB) error
	for _, snapshot := range snapshots {
		writes = append(writes, func(tx *gorm.DB) error {
			return tx.Exec("UPDATE deployments SET template_snapshot = ? WHERE id = ?", snapshot, id).Error
		})
	}
	return interveneBeforeConditionalWrites(t, st, writes...)
}

// interveneBeforeConditionalWrites runs write i just before the refresh's
// i-th conditional write of the snapshot, on a session of its own; it
// returns how many conditional writes ran.
func interveneBeforeConditionalWrites(t *testing.T, st *store.Store, interventions ...func(*gorm.DB) error) *int {
	t.Helper()
	writes := 0
	name := "test:intervene-before-snapshot-write"
	if err := st.DB().Callback().Update().Before("gorm:update").Register(name, func(tx *gorm.DB) {
		values, ok := tx.Statement.Dest.(map[string]any)
		if !ok || tx.Statement.Table != "deployments" {
			return
		}
		if _, ok := values["template_snapshot"]; !ok {
			return
		}
		writes++
		if writes > len(interventions) {
			return
		}
		if err := interventions[writes-1](tx.Session(&gorm.Session{NewDB: true})); err != nil {
			t.Errorf("intervening write: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Update().Remove(name) })
	return &writes
}

// A snapshot another write changed between the refresh's read and its write
// is read again once, and the refresh is written over what that write left:
// here an edit that changed the snapshot's extra args, which the refresh
// keeps.
func TestRefreshImageSourcesReadsAChangedSnapshotAgainOnce(t *testing.T) {
	svc, st, dep := sourcesFixture(t)
	edited := strings.Replace(dep.CatalogSelectionSnapshot, `"bfloat16"`, `"float16"`, 1)
	if edited == dep.CatalogSelectionSnapshot {
		t.Fatal("fixture: no extra args to edit")
	}
	writes := interveneBeforeSnapshotWrites(t, st, dep.ID, edited)
	refreshed, err := svc.RefreshImageSources(t.Context(), testCaller, dep.ID)
	if err != nil {
		t.Fatalf("refresh after one intervening write: %v", err)
	}
	if *writes != 2 {
		t.Fatalf("conditional writes = %d, want 2 (the first found the snapshot changed)", *writes)
	}
	want := strings.Replace(edited, oldSource, newSource, 1)
	stored, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CatalogSelectionSnapshot != want || refreshed.Deployment.CatalogSelectionSnapshot != want {
		t.Fatalf("snapshot = %s\nwant       %s", stored.CatalogSelectionSnapshot, want)
	}
}

// A snapshot changed again after it was read again is a conflict wrapping
// store.ErrStateChanged; the refresh writes nothing over either change.
func TestRefreshImageSourcesChangedTwiceIsAConflict(t *testing.T) {
	svc, st, dep := sourcesFixture(t)
	first := strings.Replace(dep.CatalogSelectionSnapshot, `"bfloat16"`, `"float16"`, 1)
	second := strings.Replace(dep.CatalogSelectionSnapshot, `"bfloat16"`, `"float32"`, 1)
	writes := interveneBeforeSnapshotWrites(t, st, dep.ID, first, second)
	_, err := svc.RefreshImageSources(t.Context(), testCaller, dep.ID)
	if KindOf(err) != KindConflict || !errors.Is(err, store.ErrStateChanged) {
		t.Fatalf("err = %v (kind %v), want a conflict wrapping ErrStateChanged", err, KindOf(err))
	}
	if *writes != 2 {
		t.Fatalf("conditional writes = %d, want 2 (one read again)", *writes)
	}
	stored, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CatalogSelectionSnapshot != second {
		t.Fatalf("snapshot = %s, want the second write's", stored.CatalogSelectionSnapshot)
	}
}

func assertSourcesCurrent(t *testing.T, err error) {
	t.Helper()
	var pe *messages.ProductError
	if KindOf(err) != KindConflict || !errors.As(err, &pe) || pe.Code() != messages.ErrorDeploymentImageSourcesCurrent {
		t.Fatalf("err = %v (kind %v), want a conflict with %s", err, KindOf(err), messages.ErrorDeploymentImageSourcesCurrent)
	}
}

// A deletion that begins after the refresh read the deployment and before it
// wrote takes the refresh's write away: the refresh reads again, finds the
// deployment being deleted, and refuses with DEPLOYMENT_DELETING; the
// snapshot stays as it was.
func TestRefreshImageSourcesRacingADeletionIsRefused(t *testing.T) {
	svc, st, dep := sourcesFixture(t)
	writes := interveneBeforeConditionalWrites(t, st, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE deployments SET desired_state = ? WHERE id = ?", store.DeployDeleting, dep.ID).Error
	})
	_, err := svc.RefreshImageSources(t.Context(), testCaller, dep.ID)
	var pe *messages.ProductError
	if KindOf(err) != KindConflict || !errors.As(err, &pe) || pe.Code() != messages.ErrorDeploymentDeleting {
		t.Fatalf("err = %v (kind %v), want a conflict with %s", err, KindOf(err), messages.ErrorDeploymentDeleting)
	}
	if *writes != 1 {
		t.Fatalf("conditional writes = %d, want 1 (the read again found the deletion)", *writes)
	}
	stored, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CatalogSelectionSnapshot != dep.CatalogSelectionSnapshot {
		t.Fatalf("snapshot = %s, want it unchanged", stored.CatalogSelectionSnapshot)
	}
}
