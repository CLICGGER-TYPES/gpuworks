package messages

// Product error codes of the network use cases (internal/server/network). The
// API package aliases them for the handlers and tests that name them.
const (
	// ErrorNetworkNotFound: the network a request names does not exist.
	ErrorNetworkNotFound = "NETWORK_NOT_FOUND"
	// ErrorNetworkTestUnsupported: the network carries no role that internal
	// tests cover.
	ErrorNetworkTestUnsupported = "NETWORK_TEST_UNSUPPORTED"
	// ErrorNetworkTestKindInvalid: the kind of a test ({kind}) does not exist,
	// or a network of this type cannot run it.
	ErrorNetworkTestKindInvalid = "NETWORK_TEST_KIND_INVALID"
	// ErrorNetworkTestPatternInvalid: a test's pattern ({pattern}) is neither
	// mesh nor ring.
	ErrorNetworkTestPatternInvalid = "NETWORK_TEST_PATTERN_INVALID"
	// ErrorNetworkTestScopeInvalid: a test's scope does not exist, or selects
	// by label and names no key.
	ErrorNetworkTestScopeInvalid = "NETWORK_TEST_SCOPE_INVALID"
	// ErrorNetworkTestNodeInvalid: a node a test names ({node}) is not on the
	// network.
	ErrorNetworkTestNodeInvalid = "NETWORK_TEST_NODE_INVALID"
	// ErrorNetworkTestNodeCount: a test covers fewer or more nodes ({count})
	// than its pattern takes ({minimum} to {maximum}).
	ErrorNetworkTestNodeCount = "NETWORK_TEST_NODE_COUNT"
	// ErrorNetworkTestTooLong: a card test's {rounds} rounds could take
	// {seconds} seconds, over the {maximum} allowed.
	ErrorNetworkTestTooLong = "NETWORK_TEST_TOO_LONG"
	// ErrorNetworkTestNoProbes: no card pair in the selected scope can be probed.
	ErrorNetworkTestNoProbes = "NETWORK_TEST_NO_PROBES"
	// ErrorNetworkTestRunning: another test of the network is running.
	ErrorNetworkTestRunning = "NETWORK_TEST_RUNNING"
)
