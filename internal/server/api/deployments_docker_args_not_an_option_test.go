package api

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// An argument in docker_args that is neither an option nor the value of one
// is refused by evaluate, create, edit and clone, with container_host_access
// off and on. A deployment stored with one is not kept: an edit is refused
// until it is removed. An account outside the default tenant reads the code
// its other docker args are refused by, once.
//
//	go test -tags tenantguard ./internal/server/api/ -run TestDeploymentDockerArgThatIsNoOption
func TestDeploymentDockerArgThatIsNoOption(t *testing.T) {
	_, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	rig := tenantRig(t, st)
	admin := rig.session
	second := tenantSession(t, rig, 2, "t2-admin", auth.RoleAdmin)
	for i, c := range []struct {
		args          []string
		arg, argument string
	}{
		{[]string{"tool"}, "tool", "tool"},
		{[]string{"--init tool"}, "--init tool", "tool"},
		{[]string{"--group-add", "video", "--"}, "--", "--"},
	} {
		for _, who := range []struct {
			name, session, code, param string
			on                         bool
		}{
			{"default-off", admin, "DOCKER_ARG_NOT_AN_OPTION", "argument", false},
			{"default-on", admin, "DOCKER_ARG_NOT_AN_OPTION", "argument", true},
			{"second", second, "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", "option", true},
		} {
			rig.session = who.session
			at := fmt.Sprintf("%s %q", who.name, c.args)
			if err := st.SetSecurityPolicy(store.SecurityPolicy{ContainerHostAccess: who.on}); err != nil {
				t.Fatal(err)
			}
			refused := func(what, method, path, body string) {
				t.Helper()
				rec := rig.do(rig.session, method, path, body)
				if got := rec.Body.String(); rec.Code != http.StatusBadRequest || !strings.Contains(got, fmt.Sprintf(`"code":%q`, who.code)) ||
					!strings.Contains(got, fmt.Sprintf(`"arg":%q`, c.arg)) || !strings.Contains(got, fmt.Sprintf(`%q:%q`, who.param, c.argument)) {
					t.Errorf("%s: %s = %d %s, want 400 %s", at, what, rec.Code, got, who.code)
				}
			}
			body := dockerArgsRequest("refused", modelID, c.args...)
			errs, _ := evaluateDockerArgs(t, rig, body)
			if len(errs) != 1 || !strings.HasPrefix(errs[0], fmt.Sprintf("%s %s %s ", deployment.FieldContainerDocker, who.code, c.arg)) {
				t.Errorf("%s: evaluate errors = %q, want one %s for %q", at, errs, who.code, c.arg)
			}
			refused("create", http.MethodPost, "/api/v1/deployments", body)

			id := createDockerArgs(t, rig, dockerArgsRequest(fmt.Sprintf("stored-%s-%d", who.name, i), modelID, "--init"))
			if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Update("container_overrides", string(mustJSON(t, map[string]any{"docker_args": c.args}))).Error; err != nil {
				t.Fatal(err)
			}
			if got := editDockerArgs(t, rig, id, c.args...); !strings.HasPrefix(got, "400") || !strings.Contains(got, fmt.Sprintf(`"code":%q`, who.code)) {
				t.Errorf("%s: edit keeping it = %s", at, got)
			}
			refused("clone", http.MethodPost, fmt.Sprintf("/api/v1/deployments/%d/clone", id), `{}`)
			if got := editDockerArgs(t, rig, id, "--init"); got != "200" {
				t.Errorf("%s: edit removing it = %s", at, got)
			}
		}
	}
	rig.session = admin
	// The value of an option not known to the platform is no such argument.
	accepted := dockerArgsRequest("later-option", modelID, "--later-option", "x", "--ulimit", "memlock=-1", "--label a=b c")
	if errs, _ := evaluateDockerArgs(t, rig, accepted); !slices.Equal(errs, nil) {
		t.Errorf("evaluate of values = %q, want no error", errs)
	}
	createDockerArgs(t, rig, accepted)
}
