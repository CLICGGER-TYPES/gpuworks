package storagemount

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReconcileDiscardsSharedMountChangedDuringObservation(t *testing.T) {
	e := newEnv(t)
	path, old := e.path("share"), e.path("old")
	if err := os.Mkdir(path, 0755); err != nil {
		t.Fatal(err)
	}
	e.h.addForeign(path, "nas:/models")
	swapped := make(chan error, 1)
	m := e.manager(func(o *Options) {
		o.Statfs = func(path string) (Usage, error) {
			err := os.Rename(path, old)
			if err == nil {
				err = os.Mkdir(path, 0755)
			}
			swapped <- err
			return e.sf.fn(path)
		}
	})
	st := one(t, m, Spec{ID: 1, Type: TypeNFS, Path: path, Export: "nas:/models"})
	select {
	case err := <-swapped:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("source was never checked")
	}
	if st.State != StateFailed || st.Writable || st.MountIdentity != "" {
		t.Fatalf("mixed observation was published: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(path, MetaDirName)); !os.IsNotExist(err) {
		t.Fatalf("replacement mount received write probe: %v", err)
	}
}

func TestSharedMountProbeStopsWhenCapacityCheckIsCanceled(t *testing.T) {
	e := newEnv(t)
	path := e.path("share")
	if err := os.Mkdir(path, 0755); err != nil {
		t.Fatal(err)
	}
	e.h.addForeign(path, "nas:/models")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := e.manager(func(o *Options) {
		o.Statfs = func(path string) (Usage, error) {
			cancel()
			return e.sf.fn(path)
		}
	})
	sp := Spec{ID: 1, Type: TypeNFS, Path: path, Export: "nas:/models"}
	if _, err := m.observeSharedMount(ctx, sp, Status{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("late capacity check returned %v", err)
	}
	if _, err := os.Stat(filepath.Join(path, MetaDirName)); !os.IsNotExist(err) {
		t.Fatalf("late capacity check performed a write probe: %v", err)
	}
}
