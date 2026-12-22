package deployment

import (
	"errors"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// lifecycleRefusal is what a refused start, stop or delete says: its Kind,
// the product code it carries ("" for none) and the error it stands for.
type lifecycleRefusal struct {
	kind Kind
	code string
	is   error
}

func (want lifecycleRefusal) check(t *testing.T, err error) {
	t.Helper()
	if err == nil || KindOf(err) != want.kind || want.is != nil && !errors.Is(err, want.is) {
		t.Fatalf("err = %v (kind %d), want kind %d of %v", err, KindOf(err), want.kind, want.is)
	}
	var product *messages.ProductError
	if !errors.As(err, &product) {
		if want.code != "" {
			t.Fatalf("err = %v without a code, want %s", err, want.code)
		}
		return
	}
	if product.Code() != want.code || len(product.Params()) != 0 {
		t.Fatalf("refused with %q %v, want %q", product.Code(), product.Params(), want.code)
	}
}

var errLifecycleDisk = errors.New("disk I/O error")

func TestStopWritesTheStoppedState(t *testing.T) {
	f := newLifecycleFake(store.DeployActive)
	for range 2 { // a stopped one is written again
		f.calls = nil
		if err := NewStopper(f, f).Stop(7); err != nil {
			t.Fatal(err)
		}
		f.wantCalls(t, "read", "state stopped")
		if f.dep.State != store.DeployStopped {
			t.Fatalf("state = %s", f.dep.State)
		}
	}
}

func TestStopRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		id    uint
		edit  func(*lifecycleFake)
		want  lifecycleRefusal
		calls []string
	}{
		{"missing", 99, nil, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read"}},
		{"another tenant's", 7, func(f *lifecycleFake) { f.foreign = true }, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read"}},
		{"unreadable", 7, func(f *lifecycleFake) { f.readErr = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, []string{"read"}},
		{"being deleted", 7, func(f *lifecycleFake) { f.dep.State = store.DeployDeleting }, lifecycleRefusal{KindConflict, messages.ErrorDeploymentDeleting, nil}, []string{"read", "state stopped"}},
		{"deleted before the write", 7, func(f *lifecycleFake) { f.writeErr = store.ErrNotFound }, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read", "state stopped"}},
		{"failed write", 7, func(f *lifecycleFake) { f.writeErr = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, []string{"read", "state stopped"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFake(store.DeployActive)
			if tc.edit != nil {
				tc.edit(f)
			}
			before := f.dep.State
			tc.want.check(t, NewStopper(f, f).Stop(tc.id))
			f.wantCalls(t, tc.calls...)
			if f.dep.State != before {
				t.Fatalf("a refused stop left the deployment %s", f.dep.State)
			}
		})
	}
}

// Both checks see the deployment as it was read, before the write, and the
// answer is the deployment read again after it.
func TestStartIsJudgedThenWrittenThenReadAgain(t *testing.T) {
	for _, state := range []store.DeploymentState{store.DeployStopped, store.DeployActive} {
		t.Run(string(state), func(t *testing.T) {
			f := newLifecycleFake(state)
			started, err := NewStarter(f, f, f).Start(7)
			if err != nil {
				t.Fatal(err)
			}
			f.wantCalls(t, "read", "host memory", "counts", "start", "read")
			if !slices.Equal(f.judged, []store.DeploymentState{state, state}) {
				t.Fatalf("judged as %v, want %s twice", f.judged, state)
			}
			if started.ID != 7 || started.State != store.DeployActive {
				t.Fatalf("started = %+v", started)
			}
		})
	}
}

func TestStartRefusals(t *testing.T) {
	const backing, counts = "TEST_HOST_BACKING", "TEST_COUNT_LIMIT"
	judged := []string{"read", "host memory", "counts"}
	written := append(slices.Clone(judged), "start")
	for _, tc := range []struct {
		name  string
		id    uint
		edit  func(*lifecycleFake)
		want  lifecycleRefusal
		calls []string
	}{
		{"missing", 99, nil, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read"}},
		{"another tenant's", 7, func(f *lifecycleFake) { f.foreign = true }, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, []string{"read"}},
		{"unreadable", 7, func(f *lifecycleFake) { f.readErr = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, []string{"read"}},
		{"host memory, before the counts", 7, func(f *lifecycleFake) {
			f.backingErr, f.countsErr = conflict(productError(backing, "", nil)), conflict(productError(counts, "", nil))
		}, lifecycleRefusal{KindConflict, backing, nil}, []string{"read", "host memory"}},
		{"unjudged host memory", 7, func(f *lifecycleFake) { f.backingErr = internal(errLifecycleDisk) }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, []string{"read", "host memory"}},
		{"count limit", 7, func(f *lifecycleFake) { f.countsErr = conflict(productError(counts, "", nil)) }, lifecycleRefusal{KindConflict, counts, nil}, judged},
		{"a check's own kind", 7, func(f *lifecycleFake) { f.countsErr = invalid(productError(counts, "", nil)) }, lifecycleRefusal{KindInvalid, counts, nil}, judged},
		{"disabled tenant", 7, func(f *lifecycleFake) { f.writeErr = store.ErrTenantDisabled }, lifecycleRefusal{KindConflict, messages.ErrorTenantDisabled, nil}, written},
		{"deleted before the write", 7, func(f *lifecycleFake) { f.writeErr = store.ErrNotFound }, lifecycleRefusal{KindNotFound, "", store.ErrNotFound}, written},
		{"failed write", 7, func(f *lifecycleFake) { f.writeErr = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, written},
		{"being deleted", 7, func(f *lifecycleFake) { f.dep.State = store.DeployDeleting }, lifecycleRefusal{KindConflict, messages.ErrorDeploymentDeleting, nil}, written},
		{"unreadable after the write", 7, func(f *lifecycleFake) { f.rereadErr = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, append(slices.Clone(written), "read")},
		{"deleted after the write", 7, func(f *lifecycleFake) { f.rereadErr = store.ErrNotFound }, lifecycleRefusal{KindInternal, "", store.ErrNotFound}, append(slices.Clone(written), "read")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFake(store.DeployStopped)
			if tc.edit != nil {
				tc.edit(f)
			}
			started, err := NewStarter(f, f, f).Start(tc.id)
			if started != nil {
				t.Fatalf("a refused start answered %+v", started)
			}
			tc.want.check(t, err)
			f.wantCalls(t, tc.calls...)
		})
	}
}
