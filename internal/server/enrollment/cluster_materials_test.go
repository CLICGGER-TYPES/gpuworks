package enrollment

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestClusterMaterialsReadsTheLiteralAnswer(t *testing.T) {
	if ClusterMaterialsPath != "/_cluster/materials" {
		t.Fatalf("path %q", ClusterMaterialsPath)
	}
	const payload = `{"materials":{"missing":{"benchmark-input":{"count":2,"oldest_seconds":45},"model-logo":{"count":1,"oldest_seconds":12}},"material_unstable":{"ssh-host-keys":1}}}`
	answer := payload
	status := http.StatusOK
	f, provider := quorumFactsClientEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != ClusterMaterialsPath || string(body) != "{}" ||
			r.Header.Get("Content-Type") != "application/json" || r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
			t.Errorf("request %s %s %q", r.Method, r.URL.Path, body)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	cert, key := catalogMember(t, f)
	client := f.client(t)

	got, err := client.ClusterMaterials(t.Context(), cert, key, provider)
	want := &ClusterMemberMaterials{
		Missing: map[string]ClusterMaterialMissing{
			"benchmark-input": {Count: 2, OldestSeconds: 45},
			"model-logo":      {Count: 1, OldestSeconds: 12},
		},
		Unstable: map[string]int{
			"ssh-host-keys": 1,
		},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("materials = %+v, %v", got, err)
	}

	answer = `{}`
	if got, err := client.ClusterMaterials(t.Context(), cert, key, provider); err != nil || got != nil {
		t.Fatalf("no gaps = %+v, %v", got, err)
	}

	status, answer = http.StatusNotFound, "404 page not found\n"
	if got, err := client.ClusterMaterials(t.Context(), cert, key, provider); !errors.Is(err, ErrMaterialsQuestionUnknown) || got != nil {
		t.Fatalf("old member = %+v, %v", got, err)
	}

	status = http.StatusOK
	answer = payload
	if _, err := client.ClusterMaterials(t.Context(), cert, key, strings.Repeat("e", 64)); err == nil {
		t.Fatal("an endpoint with another member key was accepted")
	}
}
