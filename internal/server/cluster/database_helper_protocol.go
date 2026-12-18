package cluster

import (
	"encoding/json"
	"fmt"
	"slices"
)

// HelperProtocolVersion is the version of the contract between the server and
// the database process it starts: the command-line arguments, the one-line
// announcement, and the output of the offline operations. The database process
// states the version it speaks in its announcement, and the server starts only
// one that speaks this version. A change either side cannot ignore raises it.
const HelperProtocolVersion = 1

// HelperBinaryEnv names the environment variable that overrides where the
// server finds the database process, for tests and unusual layouts. Without
// it the process is the one installed beside the server executable. Code
// that starts the server or the database process on its own (an installer,
// a single-node conversion) sets the same variable.
const HelperBinaryEnv = "GPUWORKS_DQLITE_BIN"

// HelperAllowCoreEnv names the environment variable that opts out of lowering
// RLIMIT_CORE to zero before starting the database process. By default the
// server sets both soft and hard RLIMIT_CORE to zero so a crashing database
// process never writes its in-memory replicated database to a file core dump.
// Set this variable to "1" only temporarily while investigating a crash.
const HelperAllowCoreEnv = "GPUWORKS_DQLITE_ALLOW_CORE"

// HelperExitLocalWriteFailed is the status a serving database process exits
// with after its Raft node stopped itself: a write of its own log failed (a
// full disk, a failing device) after the other voters had committed what it
// was writing, so the node can neither keep those entries nor go on without
// them. The service manager starts the member again; it loads what its disk
// holds and catches up from the leader once the disk takes writes. A server
// that does not know the status reports it as any other unexpected exit, so
// it is no part of the versioned contract and raises no version.
const HelperExitLocalWriteFailed = 75

// HelperCapabilityRaftProgress is the capability name a database process
// advertises in its "version" JSON reply when it answers the per-member Raft
// progress question (CLUSTER format 3). Capabilities evolve without raising
// HelperProtocolVersion so server and database process need not upgrade in
// lockstep.
const HelperCapabilityRaftProgress = "raft-progress"

// HelperVersion is the JSON reply of "gpuworks-dqlite version". Database
// processes built before capability advertisement reply with {"protocol":1}
// and omit capabilities.
type HelperVersion struct {
	Protocol     int      `json:"protocol"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// HasCapability reports whether the database process advertised name.
func (v HelperVersion) HasCapability(name string) bool {
	return slices.Contains(v.Capabilities, name)
}

// checkHelperProtocol refuses a database process that speaks another version
// of the contract. A process that states none predates the check.
func checkHelperProtocol(reported int) error {
	switch {
	case reported == HelperProtocolVersion:
		return nil
	case reported == 0:
		return fmt.Errorf("dqlite helper did not report a protocol version; this server supports version %d and the helper predates it, install the helper shipped with this server", HelperProtocolVersion)
	default:
		return fmt.Errorf("dqlite helper speaks protocol version %d; this server supports version %d, install the helper shipped with this server", reported, HelperProtocolVersion)
	}
}

// ParseHelperVersion decodes the JSON reply of "gpuworks-dqlite version" and
// validates its protocol version. Unknown fields are ignored so a newer helper
// remains compatible with an older server or test.
func ParseHelperVersion(raw []byte) (HelperVersion, error) {
	var v HelperVersion
	if err := json.Unmarshal(raw, &v); err != nil {
		return HelperVersion{}, fmt.Errorf("parse dqlite helper version: %w", err)
	}
	if err := checkHelperProtocol(v.Protocol); err != nil {
		return HelperVersion{}, err
	}
	return v, nil
}
