package inferenceapi

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// A contract may consist of routes alone; routes are normalized (upstream
// defaults to the path, methods to POST) and a health probe is checked.
func TestNormalizeContractAcceptsRoutesWithoutOperations(t *testing.T) {
	contract, err := NormalizeContract(Contract{
		HealthProbe: " Responds ",
		Routes: []Route{
			{Name: "inference", Path: "/api/v4/bianque-inference"},
			{Name: "alias", Path: "/v1/bianque-inference", Upstream: "/api/v4/bianque-inference", Methods: []string{"post", "POST", "get"}},
			{Name: "files", Path: "/files/*", Upstream: "/data/*", Methods: []string{"GET"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if contract.HealthProbe != HealthProbeResponds {
		t.Errorf("health probe = %q", contract.HealthProbe)
	}
	want := []Route{
		{Name: "inference", Path: "/api/v4/bianque-inference", Upstream: "/api/v4/bianque-inference", Methods: []string{"POST"}},
		{Name: "alias", Path: "/v1/bianque-inference", Upstream: "/api/v4/bianque-inference", Methods: []string{"POST", "GET"}},
		{Name: "files", Path: "/files/*", Upstream: "/data/*", Methods: []string{"GET"}},
	}
	if !reflect.DeepEqual(contract.Routes, want) {
		t.Errorf("routes = %+v\nwant %+v", contract.Routes, want)
	}
}

func TestNormalizeContractRefusesBadRoutes(t *testing.T) {
	for name, contract := range map[string]Contract{
		"nothing declared":       {},
		"unknown health probe":   {HealthProbe: "tcp", Routes: []Route{{Name: "a", Path: "/a"}}},
		"name not lower_snake":   {Routes: []Route{{Name: "Inference", Path: "/a"}}},
		"duplicate name":         {Routes: []Route{{Name: "a", Path: "/a"}, {Name: "a", Path: "/b"}}},
		"duplicate path":         {Routes: []Route{{Name: "a", Path: "/a"}, {Name: "b", Path: "/a"}}},
		"relative path":          {Routes: []Route{{Name: "a", Path: "a"}}},
		"dot segment":            {Routes: []Route{{Name: "a", Path: "/a/../b"}}},
		"empty segment":          {Routes: []Route{{Name: "a", Path: "/a//b"}}},
		"query in path":          {Routes: []Route{{Name: "a", Path: "/a?b=1"}}},
		"shell dollar":           {Routes: []Route{{Name: "a", Path: "/a$b"}}},
		"star inside":            {Routes: []Route{{Name: "a", Path: "/a*/b"}}},
		"prefix to exact":        {Routes: []Route{{Name: "a", Path: "/a/*", Upstream: "/b"}}},
		"exact to prefix":        {Routes: []Route{{Name: "a", Path: "/a", Upstream: "/b/*"}}},
		"platform chat path":     {Routes: []Route{{Name: "a", Path: "/v1/chat/completions"}}},
		"platform tokenize path": {Routes: []Route{{Name: "a", Path: "/v1/tokenize"}}},
		"platform models path":   {Routes: []Route{{Name: "a", Path: "/v1/models", Methods: []string{"GET"}}}},
		"unknown method":         {Routes: []Route{{Name: "a", Path: "/a", Methods: []string{"FETCH"}}}},
		"prefix under platform":  {Routes: []Route{{Name: "a", Path: "/v1/videos/*", Upstream: "/videos/*"}}},
	} {
		if _, err := NormalizeContract(contract); err == nil {
			t.Errorf("%s: accepted %+v", name, contract)
		}
	}
}

// A contract stored before routes existed reads as it did: no routes, the
// default health probe.
func TestStoredContractWithoutRoutesReadsUnchanged(t *testing.T) {
	var contract Contract
	if err := json.Unmarshal([]byte(`{"health_endpoint":"/health","operations":[{"type":"openai.chat"}]}`), &contract); err != nil {
		t.Fatal(err)
	}
	normalized, err := NormalizeContract(contract)
	if err != nil {
		t.Fatal(err)
	}
	if normalized.Routes != nil || normalized.HealthProbe != HealthProbeHTTP {
		t.Fatalf("legacy contract = %+v", normalized)
	}
	encoded, _ := json.Marshal(normalized)
	if strings.Contains(string(encoded), "routes") || strings.Contains(string(encoded), "health_probe") {
		t.Errorf("legacy contract gained keys: %s", encoded)
	}
}

func TestRouteTableMatch(t *testing.T) {
	routes, err := NormalizeRoutes([]Route{
		{Name: "inference", Path: "/api/v4/bianque-inference"},
		{Name: "files", Path: "/files/*", Upstream: "/data/*"},
		{Name: "files_public", Path: "/files/public/*", Upstream: "/public/*"},
		{Name: "everything", Path: "/*", Upstream: "/root/*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	table := CompileRoutes(routes)
	for _, c := range []struct {
		path, escaped           string
		name, upstream, rawPath string
		matched                 bool
	}{
		{"/api/v4/bianque-inference", "/api/v4/bianque-inference", "inference", "/api/v4/bianque-inference", "", true},
		{"/files/a/b", "/files/a/b", "files", "/data/a/b", "", true},
		{"/files/a/b c", "/files/a/b%20c", "files", "/data/a/b c", "/data/a/b%20c", true},
		{"/files/a/b", "/files/a%2Fb", "files", "/data/a/b", "/data/a%2Fb", true},
		{"/files/public/x", "/files/public/x", "files_public", "/public/x", "", true},
		{"/other", "/other", "everything", "/root/other", "", true},
		// A dot segment never matches a prefix route.
		{"/files/../admin", "/files/../admin", "", "", "", false},
		{"/files/a/./b", "/files/a/./b", "", "", "", false},
		// A platform path is never a custom route, even under a catch-all.
		{"/v1/chat/completions", "/v1/chat/completions", "", "", "", false},
		{"/v1/videos/abc/content", "/v1/videos/abc/content", "", "", "", false},
	} {
		match, ok := table.Match(c.path, c.escaped)
		if ok != c.matched || match.Route.Name != c.name || match.Upstream != c.upstream || match.UpstreamRaw != c.rawPath {
			t.Errorf("Match(%q, %q) = %+v %v, want %s %q %q %v", c.path, c.escaped, match, ok, c.name, c.upstream, c.rawPath, c.matched)
		}
	}
	if _, ok := (RouteTable{}).Match("/a", "/a"); ok {
		t.Error("an empty table matched")
	}
}

func TestSplitServePath(t *testing.T) {
	for _, c := range []struct {
		escaped, name, rest, restEscaped string
		ok                               bool
	}{
		{"/serve/bianque/api/v4/bianque-inference", "bianque", "/api/v4/bianque-inference", "/api/v4/bianque-inference", true},
		{"/serve/Qwen%2FQwen3-8B/v1/chat/completions", "Qwen/Qwen3-8B", "/v1/chat/completions", "/v1/chat/completions", true},
		{"/serve/my%20model/files/a%2Fb", "my model", "/files/a/b", "/files/a%2Fb", true},
		{"/serve/bianque/", "bianque", "/", "/", true},
		{"/serve/bianque", "bianque", "", "", true},
		{"/serve/", "", "", "", false},
		{"/serve/%20/x", "", "", "", false},
		{"/serve/%zz/x", "", "", "", false},
		{"/v1/chat/completions", "", "", "", false},
	} {
		name, rest, restEscaped, ok := SplitServePath(c.escaped)
		if name != c.name || rest != c.rest || restEscaped != c.restEscaped || ok != c.ok {
			t.Errorf("SplitServePath(%q) = %q %q %q %v, want %q %q %q %v", c.escaped, name, rest, restEscaped, ok, c.name, c.rest, c.restEscaped, c.ok)
		}
	}
	if got := ServePath("Qwen/Qwen3 $8B", "/v1/models"); got != "/serve/Qwen%2FQwen3%20%248B/v1/models" {
		t.Errorf("ServePath = %q", got)
	}
}

type testDeploymentSnapshot string

func (s testDeploymentSnapshot) DeploymentSelectionSnapshot() string { return string(s) }

// A deployment's routes are those of the contract in its catalog selection
// snapshot; a snapshot without routes, or an unreadable one, has none.
func TestDeploymentRoutesReadTheSelectionSnapshot(t *testing.T) {
	dep := testDeploymentSnapshot(`{"api":{"operations":[],"routes":[{"name":"inference","path":"/api/v4/x"}]}}`)
	routes := DeploymentRoutes(dep)
	if len(routes) != 1 || routes[0].Upstream != "/api/v4/x" || !reflect.DeepEqual(routes[0].Methods, []string{"POST"}) {
		t.Fatalf("routes = %+v", routes)
	}
	for _, snapshot := range []string{"", `{"api":{"operations":[{"type":"openai.chat"}]}}`, `{"api":{"routes":"broken"}}`, `{"api":{"routes":[{"name":"Bad","path":"/x"}]}}`} {
		if routes := DeploymentRoutes(testDeploymentSnapshot(snapshot)); routes != nil {
			t.Errorf("snapshot %q has routes %+v", snapshot, routes)
		}
	}
	if DeploymentRoutes(nil) != nil {
		t.Error("nil deployment has routes")
	}
}

func TestBuildRouteExample(t *testing.T) {
	base, err := ParseExampleBaseURL("https://gw.example.com:8443")
	if err != nil {
		t.Fatal(err)
	}
	example, err := BuildRouteExample(Route{Name: "inference", Path: "/api/v4/bianque-inference"}, "bianque", &base)
	if err != nil {
		t.Fatal(err)
	}
	if example.Request.Method != "POST" || example.Request.Endpoint != "/serve/bianque/api/v4/bianque-inference" ||
		example.Request.ContentType != "application/json" || string(example.Request.Body) != "{}" {
		t.Errorf("request = %+v", example.Request)
	}
	wantCurl := "curl -X POST \"https://gw.example.com:8443/serve/bianque/api/v4/bianque-inference\" \\\n" +
		"  -H \"Authorization: Bearer $GPUWORKS_API_KEY\" \\\n" +
		"  -H \"Content-Type: application/json\" \\\n" +
		"  --data '{}'"
	if example.Curl != wantCurl {
		t.Errorf("curl =\n%s\nwant\n%s", example.Curl, wantCurl)
	}
	if !strings.Contains(example.Python, `requests.request("POST", base_url + "/serve/bianque/api/v4/bianque-inference", headers=headers, json=payload)`) {
		t.Errorf("python =\n%s", example.Python)
	}

	get, err := BuildRouteExample(Route{Name: "files", Path: "/files/*", Methods: []string{"GET"}}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if get.Request.Endpoint != "/serve/%3Cserved-model%3E/files/" || get.Request.ContentType != "" || get.Request.Body != nil ||
		strings.Contains(get.Curl, "--data") || !strings.HasPrefix(get.Curl, `curl -X GET "$GPUWORKS_URL/serve/`) {
		t.Errorf("GET example = %+v\n%s", get.Request, get.Curl)
	}
	if _, err := BuildRouteExample(Route{Name: "Bad", Path: "/x"}, "m", nil); err == nil {
		t.Error("an invalid route rendered")
	}
}
