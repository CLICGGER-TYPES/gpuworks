package materialsync

import (
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// Every combination of what a member has of an item gives one step: it
// fetches only what is nowhere on its disk, installs from its own canonical
// copy, and copies a consumer's file into the canonical copy so others can
// fetch it. A package is fetched whole when its directory is missing.
func TestPlanCoversEveryState(t *testing.T) {
	file := Item{Class: memberdata.ClassOfflineImage, Key: strings.Repeat("a", 64), Path: "images/x.tar", Bytes: 7}
	pkg := Item{Class: memberdata.ClassCatalogPackage, Key: strings.Repeat("b", 64), Path: "catalog-packages/" + strings.Repeat("b", 64)}
	for _, c := range []struct {
		item Item
		f    Facts
		want Step
	}{
		{file, Facts{AtConsumer: true, InCopy: true}, StepNone},
		{file, Facts{AtConsumer: true}, StepKeepCopy},
		{file, Facts{InCopy: true}, StepInstall},
		{file, Facts{}, StepFetch},
		{file, Facts{ConsumerDiffers: true}, StepRepair},
		{file, Facts{ConsumerDiffers: true, InCopy: true}, StepRepair},
		{pkg, Facts{AtConsumer: true}, StepNone},
		{pkg, Facts{}, StepFetch},
		// A package has no canonical file; a stray one does not install it.
		{pkg, Facts{InCopy: true}, StepFetch},
	} {
		if got := Plan(c.item, c.f); got != c.want {
			t.Errorf("Plan(%s, %+v) = %s, want %s", c.item.Class, c.f, got, c.want)
		}
	}
	for step, name := range map[Step]string{StepNone: "none", StepKeepCopy: "keep_copy", StepInstall: "install", StepFetch: "fetch", StepRepair: "repair", Step(99): "unknown"} {
		if step.String() != name {
			t.Errorf("Step(%d) = %q, want %q", step, step.String(), name)
		}
	}
}
