package messages

// ErrorClusterDataSuperseded: this member's data belongs to a cluster
// generation an offline restore has replaced. Another member of the same
// cluster ({peer}, its enrollment address) is at generation
// {superseding_generation}, higher than this member's {generation}: the
// data directory this member started from is one from before the restore.
// The member refuses readiness, business and agent connections until it
// stops; its data directory should be removed and the member joined again
// (docs/adr/0137-membership-and-cluster-generation.md). The generations are
// decimal strings.
const ErrorClusterDataSuperseded = "CLUSTER_DATA_SUPERSEDED"

const (
	ErrorClusterUnavailable = "CLUSTER_UNAVAILABLE"
	ErrorClusterClockSkew   = "CLUSTER_CLOCK_SKEW"
)
