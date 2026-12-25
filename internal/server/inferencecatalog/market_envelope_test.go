package inferencecatalog

import (
	"errors"
	"testing"
	"testing/fstest"
)

func TestCommunityEnvelopeNeverRepacked(t *testing.T) {
	for _, name := range []string{"manifest.yaml", "models/x/y/model.yaml"} {
		for _, header := range []string{"# flitai-release-v1: broken", "\ufeff #flitai-release-v2: broken", "\n   #  flitai-release: invalid"} {
			files := fstest.MapFS{name: &fstest.MapFile{Data: []byte(header + "\nmodels: []\n")}}
			if !errors.Is(CheckUnmanagedPackage(files), ErrMarketEnvelope) {
				t.Errorf("missed %s %q", name, header)
			}
		}
	}
	if HasMarketEnvelope([]byte("# private template\nmodels: []\n")) {
		t.Fatal("private file marked as managed")
	}
}
