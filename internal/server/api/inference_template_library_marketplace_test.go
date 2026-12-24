package api

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestTemplateLibraryProtectsPrivateCopies(t *testing.T) {
	h, st, _ := templateAnswersFixture(t, flatAPIFixture("acme/public", "fp8"))
	const key = "mine/private"
	if err := st.ImportUserInferenceCatalog([]store.InferenceModel{flatAPIFixture(key, "fp8")}, false); err != nil {
		t.Fatal(err)
	}
	model, err := st.InferenceModelByModelID(key)
	if err != nil {
		t.Fatal(err)
	}
	owner := auth.Claims{TenantID: 1, UserID: 7, Role: "user"}
	origin := store.PrivateOrigin{TenantID: store.TenantID(owner.TenantID), OwnerAccountID: owner.UserID, PrivateID: model.Specs[0].ID}
	if err := st.DB().Create(&origin).Error; err != nil {
		t.Fatal(err)
	}
	for _, other := range []auth.Claims{{TenantID: 1, UserID: 8, Role: "user"}, {TenantID: 2, UserID: 7, Role: "user"}} {
		for _, tc := range []struct {
			handler       http.HandlerFunc
			method, query string
		}{
			{h.exportTemplate, http.MethodGet, ""},
			{h.deleteInferenceTemplateSpec, http.MethodDelete, "&spec=fp8"},
			{h.deleteInferenceTemplate, http.MethodDelete, ""},
		} {
			rec := httptest.NewRecorder()
			tc.handler(rec, as(httptest.NewRequest(tc.method, "/?model_id="+key+tc.query, nil), other))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s %s for tenant %d account %d returned %d", tc.method, tc.query, other.TenantID, other.UserID, rec.Code)
			}
		}
	}
	if rec := templateGet(h.exportTemplate, "model_id="+key, owner); rec.Code != http.StatusOK {
		t.Fatalf("owner export: %d %s", rec.Code, rec.Body)
	}
}

func TestTemplateLibraryKeepsCommunityOriginal(t *testing.T) {
	f := newFullTemplateFixture(t)
	const key = "acme/market"
	raw := []byte("# original packaging\nname: signed-spec\n")
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	if _, err := f.packages.PutReceived(digest, raw); err != nil {
		t.Fatal(err)
	}
	release, _, err := f.database.StoreCommunitySpec(store.VerifiedCommunitySpec{
		HubID: "hub", PlanID: "plan", ReleaseID: "release", Version: "v1", PublisherID: "author", PublisherKind: "individual",
		ManifestSHA: "manifest", Manifest: []byte("signed"), ReceivedFileSHA: digest, Model: flatAPIFixture(key, "signed-spec"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// A successful, unrelated write runs both collections under the lock.
	rec := askLibrary(t, f.handler.deleteInferenceTemplateSpec, http.MethodDelete, "/?model_id="+fullTemplateID+"&spec=scripted", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	query := "model_id=" + key
	whole := templateGet(f.handler.exportTemplate, query, templateMember)
	clone := askLibrary(t, f.handler.cloneInferenceTemplate, http.MethodPost, "/", `{"source_model_id":"acme/market","spec_source":"community","spec_name":"`+release.LocalSpecName+`"}`)
	for _, refused := range []*httptest.ResponseRecorder{whole, clone} {
		if refused.Code != http.StatusConflict || !strings.Contains(refused.Body.String(), messages.ErrorCommunityManaged) {
			t.Fatalf("managed selection: %d %s", refused.Code, refused.Body)
		}
	}
	got := templateGet(f.handler.exportTemplate, query+"&spec_source=community&spec_name="+url.QueryEscape(release.LocalSpecName), templateMember)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), raw) {
		t.Fatalf("original export: %d %q", got.Code, got.Body)
	}
}
