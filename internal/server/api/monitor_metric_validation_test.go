package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

func TestMonitorSeriesCatalogAndDynamicData(t *testing.T) {
	fake := &fakeMonitorService{catalog: []dto.MonitorMetricSeries{{Series: "extension_z"}, {Series: "extension_a"}, {Series: "extension_z"}}}
	handler := &apiHandlers{d: Deps{Monitor: fake}}
	query := func(metric string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.monitorSeries(rec, httptest.NewRequest(http.MethodGet, "/api/v1/monitor/series?metric="+metric, nil))
		return rec
	}
	for _, metric := range []string{"extension_a", "extension_z"} {
		rec := query(metric)
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"items":[],"total":0}` {
			t.Fatalf("known metric without data: %d %s", rec.Code, rec.Body.String())
		}
	}
	rec := query("nope_not_real")
	var body struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest || body.Code != "MONITOR_METRIC_INVALID" || body.Params["allowed"] != "extension_a, extension_z" {
		t.Fatalf("unknown metric: %d %s", rec.Code, rec.Body.String())
	}
	fake.catalog = append(fake.catalog, dto.MonitorMetricSeries{Series: "extension_new"})
	if rec := query("extension_new"); rec.Code != http.StatusOK {
		t.Fatalf("new catalog metric: %d %s", rec.Code, rec.Body.String())
	}
	fake.catalog = fake.catalog[:len(fake.catalog)-1]
	if rec := query("extension_new"); rec.Code != http.StatusBadRequest {
		t.Fatalf("removed catalog metric: %d %s", rec.Code, rec.Body.String())
	}
	fake.seriesCover = dto.Coverage{Partial: true, UnavailableMembers: []string{"m3:9001"}}
	if rec := query("extension_observed"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"partial":true`) {
		t.Fatalf("incomplete coverage: %d %s", rec.Code, rec.Body.String())
	}
	fake.seriesCover = dto.Coverage{}
	fake.series = []dto.MonitorSeries{{Labels: map[string]string{"node": "n1"}, Points: []dto.Point{{1000, 42}}}}
	if rec := query("extension_observed"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `[1000,42]`) {
		t.Fatalf("observed metric: %d %s", rec.Code, rec.Body.String())
	}
}
