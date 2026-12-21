package controller

// instanceViews are what other subsystems know of instances that the
// controller reads and does not own: the gateway's in-flight work, which
// times a drain (drain.go), and the output the server ingested from each
// instance, which explains a failed multi-node generation. Either may be
// nil; the controller then does without.
type instanceViews struct {
	drain  DrainProbe
	output RankOutput
}

// RankOutput is an instance's last output lines the server ingested, oldest
// first, at most lines of them; none when it holds none.
type RankOutput interface {
	LastOutput(instanceUUID string, lines int) []string
}
