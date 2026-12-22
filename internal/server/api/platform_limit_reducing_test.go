package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The reducing writes are a closed list (ADR 0091): these routes and no
// other, each served under any limit.
func TestReducingWritesAreTheDecidedOnes(t *testing.T) {
	var got []string
	for key := range platformReducingWrites {
		got = append(got, key)
	}
	slices.Sort(got)
	want := []string{
		"DELETE /api/v1/deployments/{id}",
		"DELETE /api/v1/nodes/{uuid}",
		"POST /api/v1/deployments/{id}/stop",
		"PUT /api/v1/deployments/{id}/replicas",
		"PUT /api/v1/nodes/{uuid}/gpus/scheduling",
		"PUT /api/v1/nodes/{uuid}/scheduling",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("reducing writes = %q, want %q: a change to this list is a decision (ADR 0091)", got, want)
	}
	for _, key := range want {
		method, pattern, _ := strings.Cut(key, " ")
		class, classified := classifyPlatformRoute(method, pattern, pattern, "")
		if !classified || class != platformReducing {
			t.Errorf("%s is class %d, classified %t; want reducing", key, class, classified)
		}
		for _, access := range []featuregate.Access{featuregate.ReadOnly, featuregate.Locked, featuregate.Hidden} {
			if !class.allows(access) {
				t.Errorf("%s is refused under %s", key, access)
			}
		}
	}
	// The growth on the same resources stays a change.
	for _, key := range []string{
		"POST /api/v1/deployments",
		"POST /api/v1/deployments/{id}/start",
		"POST /api/v1/deployments/{id}/restart",
		"PUT /api/v1/deployments/{id}/pd",
		"POST /api/v1/nodes",
		"POST /api/v1/nodes/install",
		"POST /api/v1/nodes/{uuid}/evict",
	} {
		method, pattern, _ := strings.Cut(key, " ")
		if class, _ := classifyPlatformRoute(method, pattern, pattern, ""); class != platformChange {
			t.Errorf("%s is class %d, want change", key, class)
		}
	}
}

// A judged route is served only when its body, decoded as its handler
// decodes it, asks for a reduction; anything else is refused like a change.
func TestReducingJudgesReadTheBodyAndFailClosed(t *testing.T) {
	for _, tc := range []struct {
		route   string
		body    string
		reduces bool
	}{
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1}`, true},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":2,"remove":["i-1"]}`, true},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":2,"place_on":["n1"]}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"units":[{"node_uuid":"n1"}]}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1,"units":[{"node_uuid":"n1"}]}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"remove":["i-1"]}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1,"grow":true}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":"1"}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1`, false},
		{"PUT /api/v1/deployments/{id}/replicas", ``, false},
		// The judge decodes with the handler's own strict rule: a key
		// stated twice and a second JSON value are refused, and a key
		// matches its field in any case.
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1,"replicas":9}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1,"replicas":"9"}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1}{"place_on":["n1"]}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1,"place_on":["n1"],"place_on":[]}`, false},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1,"PLACE_ON":["n1"]}`, false},
		// An empty list names nothing, as the handler reads it.
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1,"place_on":[],"units":[]}`, true},
		{"PUT /api/v1/deployments/{id}/replicas", `{"replicas":1,"place_on":null}`, true},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"scheduling":"cordoned"}`, true},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"scheduling":"draining"}`, true},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"scheduling":"schedulable"}`, false},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"scheduling":""}`, false},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"scheduling":"Cordoned"}`, false},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"Scheduling":"cordoned"}`, true},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"SCHEDULING":"schedulable"}`, false},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"scheduling":"cordoned","Scheduling":"schedulable"}`, false},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"scheduling":"schedulable","scheduling":"draining"}`, false},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"scheduling":"draining"}{"scheduling":"schedulable"}`, false},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `{"scheduling":"cordoned","by":"x"}`, false},
		{"PUT /api/v1/nodes/{uuid}/scheduling", `null`, false},
		{"PUT /api/v1/nodes/{uuid}/gpus/scheduling", `{"pcie_bdf":"0000:3f:00.0","scheduling":"stopped"}`, true},
		{"PUT /api/v1/nodes/{uuid}/gpus/scheduling", `{"uuid":"GPU-1","scheduling":"stopped"}`, true},
		{"PUT /api/v1/nodes/{uuid}/gpus/scheduling", `{"pcie_bdf":"0000:3f:00.0","scheduling":"schedulable"}`, false},
		{"PUT /api/v1/nodes/{uuid}/gpus/scheduling", `{"pcie_bdf":"0000:3f:00.0"}`, false},
		{"PUT /api/v1/nodes/{uuid}/gpus/scheduling", `[]`, false},
		{"PUT /api/v1/nodes/{uuid}/gpus/scheduling", `{"uuid":"GPU-1","Scheduling":"stopped"}`, true},
		{"PUT /api/v1/nodes/{uuid}/gpus/scheduling", `{"uuid":"GPU-1","scheduling":"stopped","scheduling":"schedulable"}`, false},
	} {
		judge := platformReducingWrites[tc.route]
		if judge == nil {
			t.Fatalf("%s has no judge", tc.route)
		}
		if got := judge([]byte(tc.body)); got != tc.reduces {
			t.Errorf("%s %s reduces = %t, want %t", tc.route, tc.body, got, tc.reduces)
		}
	}
	for _, route := range []string{"POST /api/v1/deployments/{id}/stop", "DELETE /api/v1/deployments/{id}", "DELETE /api/v1/nodes/{uuid}"} {
		if platformReducingWrites[route] != nil {
			t.Errorf("%s reduces whatever its body says, but names a judge", route)
		}
	}
}

// failingBody fails partway, as a client that goes away does.
type failingBody struct{ io.Reader }

func (failingBody) Close() error { return nil }
func (b failingBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		return n, errors.New("connection reset")
	}
	return n, err
}

func bodyRequest(method, path, body string) *http.Request {
	return httptest.NewRequest(method, path, strings.NewReader(body))
}

// The guard puts a judged body back whole for the handler, hands the
// handler the limit's refusal, and refuses a body it cannot read or that is
// too long to judge.
func TestServedAsReducingPutsTheBodyBack(t *testing.T) {
	refusal := messages.NewProductError(messages.ErrorPlatformLocked, "locked", nil)
	const key = "PUT /api/v1/nodes/{uuid}/scheduling"
	body := `{"scheduling":"draining"}`
	r, ok := servedAsReducing(bodyRequest(http.MethodPut, "/api/v1/nodes/n1/scheduling", body), key, refusal)
	if !ok {
		t.Fatal("a drain was not served")
	}
	if got, err := io.ReadAll(r.Body); err != nil || string(got) != body {
		t.Fatalf("the handler reads %q, %v; want %q", got, err, body)
	}
	if got := platformReducingRefusal(r.Context()); got != refusal {
		t.Fatalf("the handler's refusal = %v, want the limit's", got)
	}
	if got := platformReducingRefusal(bodyRequest(http.MethodGet, "/", "").Context()); got != nil {
		t.Fatalf("an unlimited request carries a refusal: %v", got)
	}

	broken := bodyRequest(http.MethodPut, "/api/v1/nodes/n1/scheduling", "")
	broken.Body = failingBody{strings.NewReader(body)}
	if _, ok := servedAsReducing(broken, key, refusal); ok {
		t.Fatal("a body that could not be read was served")
	}
	long := `{"scheduling":"cordoned"}` + strings.Repeat(" ", platformJudgedBodyLimit)
	if _, ok := servedAsReducing(bodyRequest(http.MethodPut, "/api/v1/nodes/n1/scheduling", long), key, refusal); ok {
		t.Fatal("a body longer than the judge reads was served")
	}
	// A route without a judge does not read its body.
	stop := bodyRequest(http.MethodPost, "/api/v1/deployments/1/stop", "")
	stop.Body = failingBody{strings.NewReader("")}
	if _, ok := servedAsReducing(stop, "POST /api/v1/deployments/{id}/stop", refusal); !ok {
		t.Fatal("a stop was refused")
	}
}

// judgedFieldClass is what a field of a judged request can do on a limited
// server.
type judgedFieldClass string

const (
	// The judge reads its value and serves only a reduction.
	judgedReducing judgedFieldClass = "reducing"
	// It names what is acted on and changes nothing by itself.
	judgedNeutral judgedFieldClass = "neutral"
	// It can make the server run or offer more: a reducing request leaves
	// it zero.
	judgedGrowing judgedFieldClass = "growing"
)

// judgedRequests are the request types the judges decode, each with a body
// that reduces and the class of every field.
var judgedRequests = []struct {
	route   string
	req     any
	allowed []string
	reduces string
	fields  map[string]judgedFieldClass
}{
	{"PUT /api/v1/deployments/{id}/replicas", replicasRequest{}, replicasReducingFields, `{"replicas":1,"remove":["i-1"]}`, map[string]judgedFieldClass{
		// The count; the handler serves only one below the stored count.
		"Replicas": judgedReducing,
		// Which replicas go: at most as many as the count drops, so it
		// picks the instances that drain and never adds one.
		"Remove": judgedReducing,
		// A multi-node deployment's replicas, written without comparing
		// the count.
		"Units": judgedGrowing,
		// Nodes for new replicas.
		"PlaceOn": judgedGrowing,
	}},
	{"PUT /api/v1/nodes/{uuid}/scheduling", dto.NodeSchedulingRequest{}, nodeSchedulingReducingFields, `{"scheduling":"cordoned"}`, map[string]judgedFieldClass{
		// Cordoned or draining reduces; schedulable is refused.
		"Scheduling": judgedReducing,
	}},
	{"PUT /api/v1/nodes/{uuid}/gpus/scheduling", dto.CardSchedulingRequest{}, cardSchedulingReducingFields, `{"pcie_bdf":"0000:3f:00.0","scheduling":"stopped"}`, map[string]judgedFieldClass{
		// The card.
		"PCIeBDF": judgedNeutral,
		"UUID":    judgedNeutral,
		// Stopped reduces; schedulable is refused.
		"Scheduling": judgedReducing,
	}},
}

// Every field of a request a judge decodes is classified here, and a judge
// serves a request only when every field outside the reducing and neutral
// ones is zero. A field added to one of these requests fails this test until
// it is classified, and is refused under a limit until a judge allows it, so
// a new field that grows usage is never served as a reduction by accident.
func TestEveryReducingJudgedFieldIsClassified(t *testing.T) {
	for _, tc := range judgedRequests {
		judge := platformReducingWrites[tc.route]
		if judge == nil {
			t.Fatalf("%s has no judge", tc.route)
		}
		ty := reflect.TypeOf(tc.req)
		var allowed []string
		for i := range ty.NumField() {
			name := ty.Field(i).Name
			class, ok := tc.fields[name]
			switch {
			case !ok:
				t.Errorf("%s.%s is not classified: say in judgedRequests whether it reduces, is neutral or grows, and allow it in the judge only if it does not grow", ty.Name(), name)
			case class == judgedReducing || class == judgedNeutral:
				allowed = append(allowed, name)
			case class != judgedGrowing:
				t.Errorf("%s.%s has class %q", ty.Name(), name, class)
			}
		}
		for name := range tc.fields {
			if _, ok := ty.FieldByName(name); !ok {
				t.Errorf("judgedRequests lists %s.%s, which the request no longer has", ty.Name(), name)
			}
		}
		if got, want := slices.Sorted(slices.Values(tc.allowed)), slices.Sorted(slices.Values(allowed)); !slices.Equal(got, want) {
			t.Errorf("%s allows %q under a limit; its reducing and neutral fields are %q", tc.route, got, want)
		}
		if !judge([]byte(tc.reduces)) {
			t.Fatalf("%s %s is not served", tc.route, tc.reduces)
		}
		// The reducing body with one growing field set is refused.
		for name, class := range tc.fields {
			if class != judgedGrowing {
				continue
			}
			req := reflect.New(ty)
			if err := json.Unmarshal([]byte(tc.reduces), req.Interface()); err != nil {
				t.Fatal(err)
			}
			field := req.Elem().FieldByName(name)
			field.Set(nonZero(t, field.Type()))
			body, err := json.Marshal(req.Interface())
			if err != nil {
				t.Fatal(err)
			}
			if judge(body) {
				t.Errorf("%s %s is served, though %s grows", tc.route, body, name)
			}
		}
	}
	// A field no judge names is refused once it is set, whatever it holds.
	type grown struct {
		Replicas *int
		Grow     bool
	}
	one := 1
	if !onlyFieldsSet(grown{Replicas: &one}, []string{"Replicas"}) || onlyFieldsSet(grown{Replicas: &one, Grow: true}, []string{"Replicas"}) {
		t.Fatal("onlyFieldsSet does not refuse a field it was not given")
	}
}

// nonZero is a value of ty that is not its zero value.
func nonZero(t *testing.T, ty reflect.Type) reflect.Value {
	t.Helper()
	switch ty.Kind() {
	case reflect.Pointer:
		v := reflect.New(ty.Elem())
		v.Elem().Set(nonZero(t, ty.Elem()))
		return v
	case reflect.Slice:
		return reflect.MakeSlice(ty, 1, 1)
	case reflect.String:
		return reflect.ValueOf("x").Convert(ty)
	case reflect.Int:
		return reflect.ValueOf(1).Convert(ty)
	case reflect.Bool:
		return reflect.ValueOf(true).Convert(ty)
	}
	t.Fatalf("no non-zero value for %s: add its kind to nonZero", ty)
	return reflect.Value{}
}
