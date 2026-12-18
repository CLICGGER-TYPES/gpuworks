package proto

import (
	"slices"
	"testing"
)

// A method added here makes the server send it without a mark on the
// request's write ledger, so a refusal after it can still answer 503: a
// method joins only once its agent handler is shown to read and nothing
// else (ADR 0147 decision 3 B).
func TestReadOnlyRPCsAreExactlyTheseMethods(t *testing.T) {
	want := []string{
		"fs.list",
		"fs.read_file",
		"fs.stat",
		"hub.node.capabilities",
		"image.exists",
		"image.inspect",
		"image.preview_path",
		"image.runtime_inspect",
		"image.runtime_list",
		"kube.node.exists",
		"kube.nodes.selected",
		"model.inspect_dir",
		"node.card_check_detail",
		"node.connection_diagnostics",
		"storage.files.list",
	}
	var got []string
	for method := range readOnlyRPCs {
		got = append(got, method)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("read-only RPCs = %q, want %q", got, want)
	}
	for _, method := range want {
		if !ReadOnlyRPC(method) {
			t.Fatalf("%s is not read-only", method)
		}
	}
	for _, changes := range []string{RPCRuntimeRestart, RPCNodeSetRuntime, RPCImagePull, RPCStorageFilesDelete, RPCNodeCardRecheck, RPCBenchProbe, RPCNodeDoctor, "an.unknown.method"} {
		if ReadOnlyRPC(changes) {
			t.Fatalf("%s is read-only: a method not shown to only read counts as changing", changes)
		}
	}
}
