package messages

import "fmt"

// A member's digest cache of its trust-root files is behind: the oldest
// digest is {oldest_age_ms} old, past {warn_ms} (2.5 proof windows) for the
// first code and past {limit_ms} (3 windows) for the second, over {entries}
// files of {bytes} bytes, read lately at {read_bytes_per_s} bytes a second
// (docs/adr/0109-member-serving-state.md, decision 10, amendment of
// 2026-12-12). The disk does not keep up with the re-reads; usually the
// page cache cannot hold the trust-root files. A notice in the member's
// health answer; under the second code the member's proofs are unanswered,
// so it closes once its admission runs out.
const (
	// ErrorClusterMaterialDigestsBehind: past {warn_ms}, not yet {limit_ms}.
	ErrorClusterMaterialDigestsBehind = "CLUSTER_MATERIAL_DIGESTS_BEHIND"
	// ErrorClusterMaterialDigestsStale: past {limit_ms}.
	ErrorClusterMaterialDigestsStale = "CLUSTER_MATERIAL_DIGESTS_STALE"
)

// ClusterMaterialDigests are the parameters of a
// ErrorClusterMaterialDigests* code.
type ClusterMaterialDigests struct {
	OldestAgeMS, WarnMS, LimitMS int64
	Entries                      int
	Bytes, ReadBytesPerSecond    int64
}

// Params are the code's parameters on the wire.
func (p ClusterMaterialDigests) Params() map[string]any {
	return map[string]any{
		"oldest_age_ms": p.OldestAgeMS, "warn_ms": p.WarnMS, "limit_ms": p.LimitMS,
		"entries": p.Entries, "bytes": p.Bytes, "read_bytes_per_s": p.ReadBytesPerSecond,
	}
}

// ClusterMaterialDigestsFallback is the English text of a
// ErrorClusterMaterialDigests* code, the same as the client's English copy;
// empty for another code.
func ClusterMaterialDigestsFallback(code string, p ClusterMaterialDigests) string {
	switch code {
	case ErrorClusterMaterialDigestsBehind:
		return fmt.Sprintf("This member's oldest trust-root digest is %d ms old, past %d ms; its disk reads %d bytes/s. At %d ms the member closes. Give it more memory or faster storage.",
			p.OldestAgeMS, p.WarnMS, p.ReadBytesPerSecond, p.LimitMS)
	case ErrorClusterMaterialDigestsStale:
		return fmt.Sprintf("This member's oldest trust-root digest is %d ms old, past the %d ms limit: its proofs have no answer and it closes. Give it more memory or faster storage.",
			p.OldestAgeMS, p.LimitMS)
	}
	return ""
}
