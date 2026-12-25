package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// installInputDriver counts the calls that reach the provider: the precheck
// and the install both list the account's instances first.
type installInputDriver struct {
	apiInstallProviderDriver
	listed atomic.Int64
}

func (d *installInputDriver) Name() string { return "api-install-input-provider" }

// ListInstances names an instance whose SSH port refuses at once, so a
// precheck that does run fails fast.
func (d *installInputDriver) ListInstances(context.Context, provider.Credentials) ([]provider.Instance, error) {
	d.listed.Add(1)
	return []provider.Instance{{ExternalID: "inst-1", Name: "inst", PublicIP: "127.0.0.1", SSHPort: 1, SSHUser: "root"}}, nil
}

const installInputRecorded = "http://10.0.0.9:8800"

// installInputRig is the four routes that take an agent's server address,
// over one store that already holds one node, reached at root@example.com.
type installInputRig struct {
	h          *apiHandlers
	st         *store.Store
	installer  *fakeInstaller
	driver     *installInputDriver
	providerID uint
	node       string
}

func newInstallInputRig(t *testing.T) *installInputRig {
	t.Helper()
	rig := &installInputRig{installer: &fakeInstaller{}, driver: &installInputDriver{}}
	rig.h, rig.st, rig.providerID = providerInstallHandlers(t, rig.driver, "api_node_install_input_test", rig.driver.Name())
	rig.h.d.NodeInstaller = rig.installer
	enableTestCredentialEncryption(t, rig.st)
	n, _, err := rig.st.CreateNodePending("present", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	rig.node = n.UUID
	if err := rig.st.SetNodeServerURL(n.UUID, installInputRecorded); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.st.SetNodeSSHCredential(n.UUID, "example.com", 22, "root", store.NodeSSHSecrets{}); err != nil {
		t.Fatal(err)
	}
	rig.driver.listed.Store(0)
	return rig
}

func (rig *installInputRig) create(body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	rig.h.createNode(rec, httptest.NewRequest(http.MethodPost, "/api/v1/nodes", strings.NewReader(body)))
	return rec
}

func (rig *installInputRig) install(body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	rig.h.installNode(rec, httptest.NewRequest(http.MethodPost, "/api/v1/nodes/install", strings.NewReader(body)))
	return rec
}

func (rig *installInputRig) cloud(body string) *httptest.ResponseRecorder {
	return postProviderInstall(rig.h, rig.providerID, body)
}

func (rig *installInputRig) record(uuid, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "/api/v1/nodes/"+uuid+"/server-url", strings.NewReader(body))
	req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"uuid": uuid}))
	rec := httptest.NewRecorder()
	rig.h.putNodeServerURL(rec, req)
	return rec
}

// untouched fails when a refused request created or changed a node, or
// reached the host or the provider.
func (rig *installInputRig) untouched(t *testing.T) {
	t.Helper()
	if got := nodeCount(t, rig.st); got != 1 {
		t.Errorf("%d nodes after a refusal, want the one that was there", got)
	}
	n, err := rig.st.NodeByUUID(rig.node)
	if err != nil {
		t.Fatal(err)
	}
	if n.ServerURL != installInputRecorded {
		t.Errorf("a refusal changed the recorded address to %q", n.ServerURL)
	}
	if rig.installer.req.Target != "" {
		t.Errorf("a refused install reached the host: %+v", rig.installer.req)
	}
	if got := rig.driver.listed.Load(); got != 0 {
		t.Errorf("a refused install asked the provider %d times", got)
	}
}

func wantInstallInput(t *testing.T, name string, rec *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if rec.Code != status || rec.Body.String() != body+"\n" {
		t.Errorf("%s = %d %s want %d %s", name, rec.Code, rec.Body, status, body)
	}
}

const (
	serverURLRequiredWire = `{"code":"SERVER_URL_REQUIRED","error":"server_url is required: the address the agent dials"}`
	serverURLSchemeWire   = `{"code":"SERVER_URL_INVALID","error":"server_url must use http:// or https://","params":{"url":"ftp://control.example"}}`
	nodeNameControlWire   = `{"code":"FIELD_INVALID","error":"name must contain valid text without control characters","params":{"detail":"must contain valid text without control characters","field":"name"}}`
	listenInvalidWire     = `{"code":"SERVER_DIAL_LISTEN_INVALID","error":"invalid server_dial_listen \"host-only\": use host:port or :port","params":{"address":"host-only"}}`
	// The SSH and the cloud install name the address as it was sent.
	listenInvalidRawWire = `{"code":"SERVER_DIAL_LISTEN_INVALID","error":"invalid server_dial_listen \" host-only \": use host:port or :port","params":{"address":" host-only "}}`
)

// Every route that takes the address the agent dials refuses the same ones,
// with the same code, text and params, and does nothing else.
func TestServerURLRefusalsAreTheSameOnEveryRoute(t *testing.T) {
	rig := newInstallInputRig(t)
	for _, tc := range []struct{ raw, want string }{
		{"", serverURLRequiredWire},
		{"  / ", serverURLRequiredWire},
		{"control.example", `{"code":"SERVER_URL_INVALID","error":"server_url must be an absolute http(s) URL","params":{"url":"control.example"}}`},
		{"10.0.0.1:8800", `{"code":"SERVER_URL_INVALID","error":"server_url must be an absolute http(s) URL","params":{"url":"10.0.0.1:8800"}}`},
		{"http://", `{"code":"SERVER_URL_INVALID","error":"server_url must be an absolute http(s) URL","params":{"url":"http:"}}`},
		{" ftp://control.example/ ", serverURLSchemeWire},
		{"ftp://admin@control.example?x=1", `{"code":"SERVER_URL_INVALID","error":"server_url must use http:// or https://","params":{"url":"ftp://admin@control.example?x=1"}}`},
		{"https://admin@control.example?x=1", `{"code":"SERVER_URL_INVALID","error":"server_url must not contain userinfo","params":{"url":"https://admin@control.example?x=1"}}`},
		{"https://control.example?x=1", `{"code":"SERVER_URL_INVALID","error":"server_url must not contain a query or fragment","params":{"url":"https://control.example?x=1"}}`},
		{"https://control.example/#top", `{"code":"SERVER_URL_INVALID","error":"server_url must not contain a query or fragment","params":{"url":"https://control.example/#top"}}`},
	} {
		address := `"server_url":"` + tc.raw + `"`
		wantInstallInput(t, "create "+tc.raw, rig.create(`{`+address+`}`), http.StatusBadRequest, tc.want)
		wantInstallInput(t, "install "+tc.raw, rig.install(`{"target":"root@other.example",`+address+`}`), http.StatusBadRequest, tc.want)
		wantInstallInput(t, "cloud install "+tc.raw, rig.cloud(`{"external_id":"inst-1",`+address+`}`), http.StatusBadRequest, tc.want)
		wantInstallInput(t, "record "+tc.raw, rig.record(rig.node, `{`+address+`}`), http.StatusBadRequest, tc.want)
	}
	rig.untouched(t)
}

// A manual enrollment checks the name, then what the server dials (the
// listen address, trimmed, then the host), then the address the agent dials.
func TestCreateNodeInputCheckOrder(t *testing.T) {
	rig := newInstallInputRig(t)
	for _, tc := range []struct{ name, body, want string }{
		{"name first", `{"name":"a\tb","connect_mode":"server_dial","server_dial_listen":"host-only"}`, nodeNameControlWire},
		{"listen before host", `{"connect_mode":"server_dial","server_dial_listen":" host-only "}`, listenInvalidWire},
		{"host required", `{"connect_mode":"server_dial","host_address":" "}`, `{"code":"HOST_ADDRESS_REQUIRED","error":"host_address is required for server_dial"}`},
		{"host invalid", `{"connect_mode":"server_dial","host_address":"10.0.0.6:99999"}`, `{"code":"HOST_ADDRESS_INVALID","error":"invalid host_address \"10.0.0.6:99999\"","params":{"address":"10.0.0.6:99999"}}`},
		{"an agent that dials has no listen address to check", `{"connect_mode":"agent_dial","server_dial_listen":"host-only","server_url":"ftp://control.example"}`, serverURLSchemeWire},
	} {
		wantInstallInput(t, tc.name, rig.create(tc.body), http.StatusBadRequest, tc.want)
	}
	rig.untouched(t)
}

// An SSH install checks the name, the listen address and the server address
// before it looks at the store, and before it asks about a host that is
// already a node.
func TestInstallNodeInputCheckOrder(t *testing.T) {
	rig := newInstallInputRig(t)
	for _, tc := range []struct{ name, body, want string }{
		{"name first", `{"target":"root@example.com","name":"a\tb","connect_mode":"server_dial","server_dial_listen":"host-only"}`, nodeNameControlWire},
		{"listen", `{"target":"root@example.com","connect_mode":"server_dial","server_dial_listen":" host-only "}`, listenInvalidRawWire},
		{"server address", `{"target":"root@example.com","connect_mode":"agent_dial","server_dial_listen":"host-only","server_url":"ftp://control.example"}`, serverURLSchemeWire},
	} {
		wantInstallInput(t, tc.name, rig.install(tc.body), http.StatusBadRequest, tc.want)
	}
	rec := rig.install(`{"target":"root@example.com","server_url":"https://control.example"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"NODE_INSTALL_HOST_ALREADY_NODE"`) {
		t.Errorf("a host that is already a node = %d %s", rec.Code, rec.Body)
	}
	rig.untouched(t)

	rig.h.d.Store = nil
	wantInstallInput(t, "no store", rig.install(`{"target":"root@example.com"}`), http.StatusBadRequest, serverURLRequiredWire)
}

// A cloud install checks the listen address, the install directory and the
// server address, in that order, before it asks whether a node may join.
func TestProviderInstallInputCheckOrder(t *testing.T) {
	rig := newInstallInputRig(t)
	guard, asked := siteCap(0)
	rig.st.AddNodeEnrollmentGuard(guard)
	const relativeDirWire = `{"code":"INSTALL_DIR_INVALID","error":"invalid install_dir \"gpuworks\": use an absolute path other than /","params":{"dir":"gpuworks"}}`
	for _, tc := range []struct{ name, body, want string }{
		{"listen first", `{"external_id":"inst-1","connect_mode":"server_dial","server_dial_listen":" host-only ","install_dir":"gpuworks"}`, listenInvalidRawWire},
		{"a blank listen address is the default", `{"external_id":"inst-1","connect_mode":"server_dial","server_dial_listen":" ","install_dir":"gpuworks"}`, relativeDirWire},
		{"directory before server address", `{"external_id":"inst-1","server_dial_listen":"host-only","install_dir":" gpuworks "}`, relativeDirWire},
		{"the root directory", `{"external_id":"inst-1","install_dir":"//"}`, `{"code":"INSTALL_DIR_INVALID","error":"invalid install_dir \"//\": use an absolute path other than /","params":{"dir":"//"}}`},
		{"server address", `{"external_id":"inst-1","install_dir":"/data/gpuworks","server_url":"ftp://control.example"}`, serverURLSchemeWire},
	} {
		wantInstallInput(t, tc.name, rig.cloud(tc.body), http.StatusBadRequest, tc.want)
	}
	if got := asked.Load(); got != 0 {
		t.Errorf("a refused input asked %d times whether a node may join", got)
	}
	rec := rig.cloud(`{"external_id":"inst-1","install_dir":"/data/gpuworks","server_url":"https://control.example"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"SITE_NODE_CAP"`) {
		t.Errorf("a refused enrollment = %d %s", rec.Code, rec.Body)
	}
	rig.untouched(t)
}

// Recording another address looks the node up, then asks whether it keeps
// one, and only then reads the address.
func TestPutNodeServerURLCheckOrder(t *testing.T) {
	rig := newInstallInputRig(t)
	const body = `{"server_url":"ftp://control.example"}`
	if rec := rig.record("no-such-node", body); rec.Code != http.StatusNotFound {
		t.Errorf("missing node = %d %s", rec.Code, rec.Body)
	}
	if err := rig.st.SetNodeServerURL(rig.node, ""); err != nil {
		t.Fatal(err)
	}
	wantInstallInput(t, "a node that keeps none", rig.record(rig.node, body), http.StatusConflict,
		`{"code":"SERVER_URL_NOT_APPLICABLE","error":"this node keeps no server address: the server dials it, or it enrolled itself"}`)
	if err := rig.st.SetNodeServerURL(rig.node, installInputRecorded); err != nil {
		t.Fatal(err)
	}
	wantInstallInput(t, "a node that keeps one", rig.record(rig.node, body), http.StatusBadRequest, serverURLSchemeWire)
	rig.untouched(t)
}

// An agent the server dials records no server address, and one that dials
// the server has no listen address to refuse: what does not apply is ignored,
// however malformed.
func TestInstallInputThatDoesNotApplyIsIgnored(t *testing.T) {
	rig := newInstallInputRig(t)
	created := func(name string, rec *httptest.ResponseRecorder, status int) *store.Node {
		t.Helper()
		var body struct {
			NodeUUID string `json:"node_uuid"`
			Node     struct {
				UUID string `json:"uuid"`
			} `json:"node"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != status {
			t.Fatalf("%s = %d %s (%v)", name, rec.Code, rec.Body, err)
		}
		n, err := rig.st.NodeByUUID(body.NodeUUID + body.Node.UUID)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return n
	}
	if n := created("create server_dial", rig.create(`{"connect_mode":"server_dial","host_address":"203.0.113.20","server_url":"ftp://control.example"}`), http.StatusCreated); n.ServerURL != "" {
		t.Errorf("a created server_dial node recorded %q", n.ServerURL)
	}
	if n := created("create agent_dial", rig.create(`{"server_dial_listen":"host-only","server_url":" https://control.example/base/ "}`), http.StatusCreated); n.ServerURL != "https://control.example/base" {
		t.Errorf("a created agent_dial node recorded %q", n.ServerURL)
	}
	if n := created("install server_dial", rig.install(`{"target":"root@other.example","connect_mode":"server_dial","server_url":"ftp://control.example"}`), http.StatusOK); n.ServerURL != "" || rig.installer.req.ServerURL != "" {
		t.Errorf("an installed server_dial node recorded %q, the installer was given %q", n.ServerURL, rig.installer.req.ServerURL)
	}
	if n := created("install agent_dial", rig.install(`{"target":"root@third.example","server_dial_listen":"host-only","server_url":" https://control.example/base/ "}`), http.StatusOK); n.ServerURL != "https://control.example/base" || rig.installer.req.ServerURL != "https://control.example/base" {
		t.Errorf("an installed agent_dial node recorded %q, the installer was given %q", n.ServerURL, rig.installer.req.ServerURL)
	}
}
