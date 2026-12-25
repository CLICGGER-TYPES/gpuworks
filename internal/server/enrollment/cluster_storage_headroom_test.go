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

func TestClusterStorageHeadroomReadsTheLiteralAnswer(t *testing.T) {
	if ClusterStorageHeadroomPath != "/_cluster/storage-headroom" {
		t.Fatalf("path %q", ClusterStorageHeadroomPath)
	}
	const sample = `{"storage_headroom":{"level":"low","available_bytes":104857600,"total_bytes":524288000,"required_bytes":150994944,"critical_bytes":75497472,"sampled_at":"2026-12-19T05:00:00Z"}}`
	answer := sample
	status := http.StatusOK
	f, provider := quorumFactsClientEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != ClusterStorageHeadroomPath || string(body) != "{}" ||
			r.Header.Get("Content-Type") != "application/json" || r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
			t.Errorf("request %s %s %q", r.Method, r.URL.Path, body)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	cert, key := catalogMember(t, f)
	client := f.client(t)

	got, err := client.ClusterStorageHeadroom(t.Context(), cert, key, provider)
	want := &ClusterStorageHeadroom{
		Level:          "low",
		AvailableBytes: 104857600,
		TotalBytes:     524288000,
		RequiredBytes:  150994944,
		CriticalBytes:  75497472,
		SampledAt:      time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC),
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("headroom = %+v, %v", got, err)
	}

	answer = `{}`
	if got, err := client.ClusterStorageHeadroom(t.Context(), cert, key, provider); err != nil || got != nil {
		t.Fatalf("unsampled = %+v, %v", got, err)
	}

	status, answer = http.StatusNotFound, "404 page not found\n"
	if got, err := client.ClusterStorageHeadroom(t.Context(), cert, key, provider); !errors.Is(err, ErrStorageHeadroomQuestionUnknown) || got != nil {
		t.Fatalf("old member = %+v, %v", got, err)
	}

	status = http.StatusOK
	for _, bad := range []string{`not json`, `{"storage_headroom":{"level":"bogus","total_bytes":10}}`, `{"storage_headroom":{"level":"ok","total_bytes":0}}`} {
		answer = bad
		if got, err := client.ClusterStorageHeadroom(t.Context(), cert, key, provider); err == nil || got != nil {
			t.Fatalf("answer %q = %+v, %v", bad, got, err)
		}
	}

	answer = sample
	if _, err := client.ClusterStorageHeadroom(t.Context(), cert, key, strings.Repeat("e", 64)); err == nil {
		t.Fatal("an endpoint with another member key was accepted")
	}
}
