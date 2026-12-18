package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMonitorSignalsTimeAliases(t *testing.T) {
	for name, query := range map[string]string{
		"canonical":   "from=1000&to=2000",
		"legacy":      "start=1000&end=2000",
		"mixed start": "start=1000&to=2000",
		"mixed end":   "from=1000&end=2000",
		"same values": "from=1000&start=01000&to=2000&end=02000",
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeMonitorService{}
			rec := getSignals(t, func(d *Deps) { d.Monitor = fake }, "/api/v1/monitor/deployments/7/signals?"+query+"&step=30s", true)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if len(fake.signalsArgs) != 1 || fake.signalsArgs[0] != (signalsCall{7, 1000, 2000, 30 * time.Second}) {
				t.Fatalf("signals args=%+v", fake.signalsArgs)
			}
		})
	}
}

func TestMonitorSignalsRejectsAliasConflictsAndInvalidBounds(t *testing.T) {
	for name, query := range map[string]string{
		"from conflict": "from=1000&start=1001&to=2000",
		"repeated":      "from=1000&from=1001&to=2000",
		"to conflict":   "from=1000&to=2000&end=2001",
		"invalid alias": "from=1000&start=abc&to=2000",
		"empty from":    "from=&to=2000",
		"empty alias":   "from=1000&start=&to=2000",
		"empty to":      "from=1000&to=",
		"invalid to":    "from=1000&to=abc",
		"from missing":  "to=2000",
		"zero":          "from=0&to=2000",
		"negative":      "from=-1&to=2000",
		"fraction":      "from=1.5&to=2000",
		"overflow":      "from=9223372036854775808&to=2000",
		"reversed":      "from=2000&to=1000",
		"equal":         "from=1000&to=1000",
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeMonitorService{}
			rec := getSignals(t, func(d *Deps) { d.Monitor = fake }, "/api/v1/monitor/deployments/7/signals?"+query, true)
			var body struct {
				Code   string            `json:"code"`
				Params map[string]string `json:"params"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusBadRequest || body.Code != ErrorMonitorRangeInvalid || body.Params["detail"] == "" {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(body.Params["detail"], "from") && !strings.Contains(body.Params["detail"], "to") {
				t.Fatalf("detail does not identify canonical parameter: %s", body.Params["detail"])
			}
			if len(fake.signalsArgs) != 0 {
				t.Fatalf("invalid query reached service: %+v", fake.signalsArgs)
			}
		})
	}
}

func TestMonitorSignalsCanonicalEndDefaultsToNow(t *testing.T) {
	fake := &fakeMonitorService{}
	before := time.Now().UnixMilli()
	rec := getSignals(t, func(d *Deps) { d.Monitor = fake }, "/api/v1/monitor/deployments/7/signals?from=1000", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	call := fake.signalsArgs[0]
	if call.startMS != 1000 || call.endMS < before || call.endMS > time.Now().UnixMilli() || call.step != 0 {
		t.Fatalf("args=%+v", call)
	}
}
