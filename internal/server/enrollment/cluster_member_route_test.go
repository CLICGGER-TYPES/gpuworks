package enrollment

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestClusterMemberRouteReadsTheLiteralAnswer(t *testing.T) {
	if ClusterMemberRoutePath != "/_cluster/member-route" {
		t.Fatalf("path %q", ClusterMemberRoutePath)
	}
	const sample = `{"member_route":{"leader_id":1,"down":true,"refusal":"leader_unreachable","failures":3,"failing_since":"2026-12-08T02:30:00Z"}}`
	answer := sample
	status := http.StatusOK
	f, provider := quorumFactsClientEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != ClusterMemberRoutePath || string(body) != "{}" ||
			r.Header.Get("Content-Type") != "application/json" || r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
			t.Errorf("request %s %s %q", r.Method, r.URL.Path, body)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	cert, key := catalogMember(t, f)
	client := f.client(t)

	since := time.Date(2026, 12, 8, 2, 30, 0, 0, time.UTC)
	got, err := client.ClusterMemberRoute(t.Context(), cert, key, provider)
	want := &ClusterMemberRoute{
		LeaderID:     1,
		Down:         true,
		Refusal:      "leader_unreachable",
		Failures:     3,
		FailingSince: &since,
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("member route = %+v, %v", got, err)
	}

	answer = `{}`
	if got, err := client.ClusterMemberRoute(t.Context(), cert, key, provider); err != nil || got != nil {
		t.Fatalf("empty = %+v, %v", got, err)
	}

	status, answer = http.StatusNotFound, "404 page not found\n"
	if got, err := client.ClusterMemberRoute(t.Context(), cert, key, provider); !errors.Is(err, ErrMemberRouteQuestionUnknown) || got != nil {
		t.Fatalf("old member = %+v, %v", got, err)
	}

	status = http.StatusOK
	for _, bad := range []string{`not json`, `{"member_route":{"down":true}}`} {
		answer = bad
		if got, err := client.ClusterMemberRoute(t.Context(), cert, key, provider); err == nil || got != nil {
			t.Fatalf("answer %q = %+v, %v", bad, got, err)
		}
	}

	answer = sample
	if _, err := client.ClusterMemberRoute(t.Context(), cert, key, strings.Repeat("e", 64)); err == nil {
		t.Fatal("an endpoint with another member key was accepted")
	}
}
