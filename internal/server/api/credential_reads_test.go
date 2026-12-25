package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// credentialWorld is a router over a store holding every credential a GET
// could hand out: a node's token (the agent's identity), a Kubernetes and
// a Slurm cluster's enrollment tokens, and two nodes' SSH password and
// private key, and a deployment whose environment and engine arguments hold
// secrets, one under a name that does not suggest it. The tokens are the ones the store generated, so a response
// that carries one carries the real thing; the SSH secrets are canaries.
type credentialWorld struct {
	rig                          *tokenRig
	node, kube, slurm            string
	nodeToken, kubeToken         string
	slurmToken                   string
	sshPassword, sshKey          string
	read, recoverable, write     string
	passwordNode, privateKeyNode string
	launch                       launchWorld
}

func newCredentialWorld(t *testing.T) *credentialWorld {
	t.Helper()
	rig := newTokenRig(t, withEveryCoreMount, withPublishedChannel(t), func(d *Deps) { d.Bus = bus.New() })
	t.Cleanup(func() { _ = rig.st.Close() })
	box, err := auth.NewSecretbox("credential-reads")
	if err != nil {
		t.Fatal(err)
	}
	rig.st.SetSecretbox(box)
	w := &credentialWorld{rig: rig,
		sshPassword: "canary-ssh-password-5f1c",
		sshKey:      "canary-ssh-private-key-9d27",
	}
	node, token, err := rig.st.CreateNodePending("credential-node", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	w.node, w.nodeToken = node.UUID, token
	// With the address it connects to, the node has an install command.
	if err := rig.st.SetNodeServerURL(node.UUID, "https://gpuworks.example"); err != nil {
		t.Fatal(err)
	}
	kube, err := rig.st.CreateKubeCluster(store.KubeCluster{Name: "credential-kube", Namespace: "gpuworks-system", ServerURL: "https://gpuworks.example"})
	if err != nil {
		t.Fatal(err)
	}
	w.kube, w.kubeToken = kube.UUID, kube.Token
	slurm, err := rig.st.CreateSlurmCluster(store.SlurmCluster{Name: "credential-slurm", ServerURL: "https://gpuworks.example",
		RunAs: store.SlurmDefaultRunAs, InstallDir: store.SlurmDefaultInstallDir})
	if err != nil {
		t.Fatal(err)
	}
	w.slurm, w.slurmToken = slurm.UUID, slurm.Token
	for _, n := range []struct {
		name    string
		secrets store.NodeSSHSecrets
		uuid    *string
	}{
		{"credential-ssh-password", store.NodeSSHSecrets{Password: w.sshPassword}, &w.passwordNode},
		{"credential-ssh-key", store.NodeSSHSecrets{PrivateKeyPEM: "-----BEGIN OPENSSH PRIVATE KEY-----\n" + w.sshKey + "\n-----END OPENSSH PRIVATE KEY-----\n"}, &w.privateKeyNode},
	} {
		row, _, err := rig.st.CreateNodePending(n.name, "agent_dial")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rig.st.SetNodeSSHCredential(row.UUID, "gpu.example", 22, "root", n.secrets); err != nil {
			t.Fatal(err)
		}
		*n.uuid = row.UUID
	}
	w.launch = addLaunchSecrets(t, rig)
	w.read, w.recoverable, w.write = rig.mint("read"), rig.mint("recoverable"), rig.mint("write")
	return w
}

// get is GET path with bearer: the status, the product code ("-" for none)
// and the body. A stream is read until the deadline, half a second.
func (w *credentialWorld) get(t *testing.T, bearer, path string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	w.rig.h.ServeHTTP(rec, req)
	var product struct {
		Code string `json:"code"`
	}
	code := "-"
	if json.Unmarshal(rec.Body.Bytes(), &product) == nil && product.Code != "" {
		code = product.Code
	}
	return rec.Code, code, rec.Body.String()
}

// callers are the platform tokens of each scope and a login session, by name.
func (w *credentialWorld) callers() []struct{ name, bearer string } {
	return []struct{ name, bearer string }{
		{"read_token", w.read}, {"recoverable_token", w.recoverable}, {"write_token", w.write}, {"session", w.rig.session},
	}
}

// The web terminal is a root shell on a node: it takes a login session and
// no platform token, whatever its scope (GWKS-1020). A write token opened it
// before; it no longer does.
//
//	go test ./internal/server/api -run '^TestTheTerminalTakesOnlyALoginSession$' -count=1
func TestTheTerminalTakesOnlyALoginSession(t *testing.T) {
	w := newCredentialWorld(t)
	path := "/api/v1/nodes/" + w.node + "/terminal"
	for _, c := range w.callers() {
		status, code, _ := w.get(t, c.bearer, path)
		refused := status == http.StatusForbidden && code == ErrorPlatformTokenNotAllowed
		if want := c.name != "session"; refused != want {
			t.Errorf("%s: terminal answered %d %s; refused with %s = %v, want %v", c.name, status, code, ErrorPlatformTokenNotAllowed, refused, want)
		}
	}
}

// The two GETs that answer with an enrollment token - the Kubernetes
// manifest and the Slurm setup commands - are registered as irreversible:
// whoever holds the token can bring machines into the platform, which no
// later request undoes. A read or a recoverable token is refused with its
// scope's code; a write token and a login session get the token.
//
//	go test ./internal/server/api -run '^TestCredentialReadsNeedAWriteToken$' -count=1
func TestCredentialReadsNeedAWriteToken(t *testing.T) {
	w := newCredentialWorld(t)
	for _, r := range []struct{ path, token string }{
		{"/api/v1/kube/clusters/" + w.kube + "/manifest", w.kubeToken},
		{"/api/v1/slurm/clusters/" + w.slurm + "/setup", w.slurmToken},
	} {
		for _, c := range w.callers() {
			status, code, body := w.get(t, c.bearer, r.path)
			want := map[string]string{
				"read_token":        "403 " + ErrorPlatformTokenReadOnly,
				"recoverable_token": "403 " + ErrorPlatformTokenRecoverableOnly,
				"write_token":       "200 -",
				"session":           "200 -",
			}[c.name]
			if got := fmt.Sprintf("%d %s", status, code); got != want {
				t.Errorf("%s %s = %s, want %s", c.name, r.path, got, want)
			}
			if handed := strings.Contains(body, r.token); handed != (status == http.StatusOK) {
				t.Errorf("%s %s: the enrollment token is in the answer = %v with status %d", c.name, r.path, handed, status)
			}
		}
	}
}

// The fields that carry a credential in a list or a detail - a Kubernetes
// entry's apply and verify commands, a Slurm entry's setup, check, remove
// and uninstall commands, a node's token and install command - go only to
// whoever is offered the action that hands the credential out (the
// claims' Offers): a write token and a login session, not a read or a
// recoverable token. The rest of the answer is the same for all four.
//
//	go test ./internal/server/api -run '^TestCredentialFieldsGoOnlyToWhoMayHandThemOut$' -count=1
func TestCredentialFieldsGoOnlyToWhoMayHandThemOut(t *testing.T) {
	w := newCredentialWorld(t)
	for _, r := range []struct {
		path, item string
		fields     []string
		token      string
	}{
		{"/api/v1/kube/clusters", w.kube, []string{"apply_command", "verify_command"}, w.kubeToken},
		{"/api/v1/slurm/clusters", w.slurm, []string{"setup_command", "check_command", "remove_command", "uninstall_agents_command"}, w.slurmToken},
		{"/api/v1/nodes/" + w.node, "", []string{"token", "install_command"}, w.nodeToken},
	} {
		for _, c := range w.callers() {
			status, code, body := w.get(t, c.bearer, r.path)
			if status != http.StatusOK {
				t.Fatalf("%s %s = %d %s", c.name, r.path, status, code)
			}
			fields := credentialFieldsOf(t, body, r.item)
			offered := c.name == "write_token" || c.name == "session"
			for _, f := range r.fields {
				v, present := fields[f]
				if present != offered {
					t.Errorf("%s %s: %s present = %v, want %v", c.name, r.path, f, present, offered)
				}
				if present && f != "verify_command" && !strings.Contains(fmt.Sprint(v), r.token) {
					t.Errorf("%s %s: %s = %v does not carry the credential", c.name, r.path, f, v)
				}
			}
			if handed := strings.Contains(body, r.token); handed != offered {
				t.Errorf("%s %s: the credential is in the answer = %v, want %v", c.name, r.path, handed, offered)
			}
		}
	}
}

// credentialFieldsOf is the JSON object of body: the item with uuid of a
// list ({"items": [...]}), or the body itself when uuid is "".
func credentialFieldsOf(t *testing.T, body, uuid string) map[string]any {
	t.Helper()
	if uuid == "" {
		var out map[string]any
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		return out
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	for _, item := range list.Items {
		if item["uuid"] == uuid {
			return item
		}
	}
	t.Fatalf("no item %s in %s", uuid, body)
	return nil
}

// A read token gets no secret of a deployment's launch either; a recoverable
// one may edit the deployment and reads them (launch_secrets_test.go).
//
// No GET answers a read or a recoverable token with a credential, and no
// GET answers anyone with an SSH secret. Every GET route of the inventory
// is asked, a {uuid} and an {id} filled with the entities of the world, so a
// route added later is checked without being listed anywhere. The canaries
// are the credentials themselves; the write token and the session seeing
// the tokens where they belong (TestCredentialFieldsGoOnlyToWhoMayHandThemOut,
// TestCredentialReadsNeedAWriteToken) keeps this from passing on a world
// that holds none.
//
// Not covered: what a stream (server-sent events, a log follow) writes
// after its first half second - each request here ends there - and an
// extension's routes, which an enterprise build mounts (licence and single
// sign-on configuration among them), which are left to that build. The
// canaries are looked for as written: a credential sent encoded (base64,
// percent-escaped beyond what a URL needs) would not be found.
//
//	go test ./internal/server/api -run '^TestNoGETHandsANarrowTokenACredential$' -count=1
func TestNoGETHandsANarrowTokenACredential(t *testing.T) {
	w := newCredentialWorld(t)
	tokens := map[string]string{"node token": w.nodeToken, "kube enrollment token": w.kubeToken, "slurm enrollment token": w.slurmToken}
	ssh := map[string]string{"SSH password": w.sshPassword, "SSH private key": w.sshKey}
	launch := map[string]string{"launch environment value": launchEnvCanary, "launch environment value of an innocent name": launchPlainCanary, "engine key of --api-key": launchKeyCanary}
	uuids := []string{w.node, w.kube, w.slurm, w.passwordNode, w.privateKeyNode, w.launch.instance}
	ids := []string{fmt.Sprint(w.launch.deployment)}
	if w.launch.benchmark != w.launch.deployment {
		ids = append(ids, fmt.Sprint(w.launch.benchmark))
	}
	asked := 0
	for _, route := range inventoryRoutes(t, w.rig.h) {
		method, pattern := route[0], route[1]
		if method != http.MethodGet {
			continue
		}
		paths := []string{pattern}
		if strings.Contains(pattern, "{uuid}") {
			paths = paths[:0]
			for _, u := range uuids {
				paths = append(paths, strings.ReplaceAll(pattern, "{uuid}", u))
			}
		}
		if strings.Contains(pattern, "{id}") {
			paths = paths[:0]
			for _, id := range ids {
				paths = append(paths, strings.ReplaceAll(pattern, "{id}", id))
			}
		}
		for _, p := range paths {
			path := routePath(t, p)
			for _, c := range w.callers() {
				_, _, body := w.get(t, c.bearer, path)
				asked++
				for what, secret := range ssh {
					if strings.Contains(body, secret) {
						t.Errorf("GET %s answers %s with the %s", path, c.name, what)
					}
				}
				for what, secret := range launch {
					if c.name == "read_token" && strings.Contains(body, secret) {
						t.Errorf("GET %s answers %s with the %s", path, c.name, what)
					}
				}
				if c.name != "read_token" && c.name != "recoverable_token" {
					continue
				}
				for what, secret := range tokens {
					if strings.Contains(body, secret) {
						t.Errorf("GET %s answers a %s with the %s", path, c.name, what)
					}
				}
			}
		}
	}
	if asked < 400 {
		t.Fatalf("asked %d GETs; the inventory walk lost the routes", asked)
	}
}
