package proxy

import (
	"reflect"

	"gpuworks.ai/gpuworks/internal/server/proxy/plane"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// planeRow is a store row as the gateway's own type: each field of T from the
// store row's field of the same name, as storeplane projects it.
func planeRow[T any](row any) T {
	var out T
	to, from := reflect.ValueOf(&out).Elem(), reflect.ValueOf(row)
	for i := range to.NumField() {
		to.Field(i).Set(from.FieldByName(to.Type().Field(i).Name).Convert(to.Field(i).Type()))
	}
	return out
}

func testPlaneDeployment(d *store.Deployment) *plane.Deployment {
	if d == nil {
		return nil
	}
	out := planeRow[plane.Deployment](*d)
	return &out
}

func testPlaneInstances(in []store.Instance) []plane.Instance {
	out := make([]plane.Instance, len(in))
	for i, row := range in {
		out[i] = planeRow[plane.Instance](row)
	}
	return out
}

func testPlaneScope(scope *store.APIKeyIdentity) *plane.APIKeyIdentity {
	if scope == nil {
		return nil
	}
	out := planeRow[plane.APIKeyIdentity](*scope)
	return &out
}

// The selection tests read a refusal as the status and English message the
// client receives.

func (p *Proxy) selectStatus(modelName string) (*plane.Deployment, target, int, string, bool) {
	dep, tgt, rejection, asleep := p.selectDeploymentInstance(modelName)
	return dep, tgt, rejection.status(), rejection.message(), asleep
}

func (p *Proxy) selectScopedStatus(scope *store.APIKeyIdentity, modelName, affinity string) (*plane.Deployment, target, int, string, bool) {
	dep, tgt, rejection, asleep := p.selectScopedDeploymentInstance(plane.DefaultTenantID, testPlaneScope(scope), modelName, affinity, admission{})
	return dep, tgt, rejection.status(), rejection.message(), asleep
}

func (p *Proxy) selectDistributedStatus(dep *store.Deployment, insts []store.Instance, modelName, affinity string) (target, int, string, bool) {
	tgt, rejection, asleep := p.selectDistributedInstance(testPlaneDeployment(dep), testPlaneInstances(insts), modelName, affinity, admission{})
	return tgt, rejection.status(), rejection.message(), asleep
}
