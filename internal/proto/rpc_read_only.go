package proto

// readOnlyRPCs are the node RPCs that change nothing: on the node, in its
// runtime, its files or anything it reaches. The server marks every other
// RPC on the request's write ledger before it sends it (ADR 0147 decision 3
// B): an RPC not listed here is taken to change something. A method joins
// only when its handler on the agent reads and nothing else; a probe that
// opens a listener, a check that records its answer or a download does not.
// TestReadOnlyRPCsAreExactlyTheseMethods pins the list.
var readOnlyRPCs = map[string]bool{
	RPCNodeConnectionDiagnostics: true,
	RPCFSList:                    true,
	RPCFSReadFile:                true,
	RPCFSStat:                    true,
	RPCModelInspectDir:           true,
	RPCImagePreviewPath:          true,
	RPCImageInspect:              true,
	RPCImageExists:               true,
	RPCImageRuntimeList:          true,
	RPCImageRuntimeInspect:       true,
	RPCKubeNodeExists:            true,
	RPCKubeNodesSelected:         true,
	RPCStorageFilesList:          true,
	RPCNodeCardCheckDetail:       true,
	RPCNodeCapabilities:          true,
}

// ReadOnlyRPC reports whether method is a node RPC that changes nothing.
func ReadOnlyRPC(method string) bool { return readOnlyRPCs[method] }
