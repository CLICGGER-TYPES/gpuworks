package storeplane

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/priority"
	"gpuworks.ai/gpuworks/internal/server/proxy/plane"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// filled is a T with every scalar field set to a value no other field has.
func filled[T any](t *testing.T) T {
	t.Helper()
	var out T
	v := reflect.ValueOf(&out).Elem()
	for i := range v.NumField() {
		f, at := v.Field(i), time.Unix(int64(i+1), 0)
		switch f.Interface().(type) {
		case time.Time:
			f.Set(reflect.ValueOf(at))
			continue
		case *time.Time:
			f.Set(reflect.ValueOf(&at))
			continue
		}
		switch f.Kind() {
		case reflect.String:
			f.SetString(v.Type().Field(i).Name)
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Int, reflect.Int64:
			f.SetInt(int64(i + 1))
		case reflect.Uint, reflect.Uint64:
			f.SetUint(uint64(i + 1))
		}
	}
	return out
}

// sameFields fails unless every field of the plane's row holds the value of
// the store row's field of the same name.
func sameFields(t *testing.T, row, own any) {
	t.Helper()
	got, want := reflect.ValueOf(row), reflect.ValueOf(own)
	for i := range got.NumField() {
		name := got.Type().Field(i).Name
		from := want.FieldByName(name)
		if !from.IsValid() {
			t.Errorf("%T.%s: the store row has no such field", row, name)
			continue
		}
		if from.IsZero() {
			t.Errorf("%T.%s: the test leaves it zero, so it proves nothing", row, name)
		}
		if !reflect.DeepEqual(got.Field(i).Interface(), from.Convert(got.Field(i).Type()).Interface()) {
			t.Errorf("%T.%s = %v, the store row has %v", row, name, got.Field(i), from)
		}
	}
}

// A field declared on a plane row and forgotten in its projection would read
// as zero in the gateway.
func TestPlaneRowsCarryEveryFieldTheyDeclare(t *testing.T) {
	dep := filled[store.Deployment](t)
	sameFields(t, toPlaneDeployment(dep), dep)
	in := filled[store.Instance](t)
	sameFields(t, toPlaneInstance(in), in)
	key := filled[store.APIKeyIdentity](t)
	key.Deployments = map[uint]struct{}{7: {}}
	key.Priority = filled[priority.Binding](t)
	sameFields(t, toPlaneAPIKeyIdentity(key), key)
}

// The gateway answers 401, 403 TENANT_DISABLED, 403 USER_DISABLED or 503 by
// which sentinel a key check returns: each of the store's is exactly one of
// the plane's.
func TestKeyRefusalsAreToldApart(t *testing.T) {
	planes := []error{plane.ErrInvalidAPIKey, plane.ErrUserDisabled, plane.ErrTenantDisabled, plane.ErrNotFound}
	for i, own := range []error{store.ErrInvalidAPIKey, store.ErrUserDisabled, store.ErrTenantDisabled, store.ErrNotFound} {
		for j, sentinel := range planes {
			if got := errors.Is(mapNotFound(own), sentinel); got != (i == j) {
				t.Errorf("errors.Is(%v, %v) = %v", own, sentinel, got)
			}
		}
	}
}
