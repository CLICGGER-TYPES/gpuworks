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

// docker_args that end with an option whose value is missing are refused by
// evaluate, create, edit and clone, with container_host_access off and on. A
// deployment stored with them is not kept: an edit is refused until the
// option is removed. An account outside the default tenant reads the same
// code, or the one an option it may not use at all is refused by, once.
//
//	go test -tags tenantguard ./internal/server/api/ -run TestDeploymentDockerOptionWithoutItsValue
func TestDeploymentDockerOptionWithoutItsValue(t *testing.T) {
	_, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	rig := tenantRig(t, st)
	admin := rig.session
	second := tenantSession(t, rig, 2, "t2-admin", auth.RoleAdmin)
	const missing, tenantRefused = "DOCKER_ARG_VALUE_MISSING", "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED"
	for i, c := range []struct {
		args                    []string
		arg, option, secondCode string
	}{
		{[]string{"--hostname"}, "--hostname", "--hostname", missing},
		{[]string{"--init -u"}, "--init -u", "--user", missing},
		{[]string{"--init", "--ulimit"}, "--ulimit", "--ulimit", tenantRefused},
	} {
		for _, who := range []struct {
			name, session, code string
			on                  bool
		}{
			{"default-off", admin, missing, false},
			{"default-on", admin, missing, true},
			{"second", second, c.secondCode, true},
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
					!strings.Contains(got, fmt.Sprintf(`"arg":%q`, c.arg)) || !strings.Contains(got, fmt.Sprintf(`"option":%q`, c.option)) {
					t.Errorf("%s: %s = %d %s, want 400 %s", at, what, rec.Code, got, who.code)
				}
			}
			body := dockerArgsRequest("refused", modelID, c.args...)
			errs, _ := evaluateDockerArgs(t, rig, body)
			if want := []string{fmt.Sprintf("%s %s %s %s", deployment.FieldContainerDocker, who.code, c.arg, c.option)}; !slices.Equal(errs, want) {
				t.Errorf("%s: evaluate errors = %q, want %q", at, errs, want)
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
	// An option not known to the platform may be a flag.
	accepted := dockerArgsRequest("later-option", modelID, "--hostname", "x", "--later-option")
	if errs, _ := evaluateDockerArgs(t, rig, accepted); len(errs) != 0 {
		t.Errorf("evaluate of an unknown option at the end = %q, want no error", errs)
	}
	createDockerArgs(t, rig, accepted)
}
