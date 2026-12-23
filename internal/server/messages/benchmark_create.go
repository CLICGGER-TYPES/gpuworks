package messages

// Codes that refuse what a request to create an evaluation asks for.
const (
	// ErrorBenchmarkAgenticInvalid: the dataset of a new evaluation is not one it can
	// run, whatever its kind; {detail} says why.
	ErrorBenchmarkAgenticInvalid = "BENCHMARK_AGENTIC_CONFIG_INVALID"
	// ErrorBenchmarkParameterInvalid: a value of the request is wrong; {field} is its
	// path in the request.
	ErrorBenchmarkParameterInvalid = "BENCHMARK_PARAMETER_INVALID"
	// ErrorBenchmarkLoadValueInvalid: a load setting ({field}) is outside {min} to {max}.
	ErrorBenchmarkLoadValueInvalid = "BENCHMARK_LOAD_VALUE_INVALID"
	// ErrorBenchmarkOpenLoopMode: arrival-rate load was asked for in a {mode} that does
	// not drive it.
	ErrorBenchmarkOpenLoopMode = "BENCHMARK_OPEN_LOOP_MODE"
	// ErrorBenchmarkLoadFieldNotApplicable: the search document sets {field}, which its
	// {load_model} never reads.
	ErrorBenchmarkLoadFieldNotApplicable = "BENCHMARK_LOAD_FIELD_NOT_APPLICABLE"
	// ErrorBenchmarkConflictPolicyAmbiguous: a create sent allow_conflict and a
	// conflict_policy {conflict_policy} other than start.
	ErrorBenchmarkConflictPolicyAmbiguous = "BENCHMARK_CONFLICT_POLICY_AMBIGUOUS"
	// ErrorBenchmarkAgentArrivalUnsupported: the agent of the load's {node} predates
	// arrival-rate load.
	ErrorBenchmarkAgentArrivalUnsupported = "BENCHMARK_AGENT_ARRIVAL_UNSUPPORTED"
	// ErrorBenchmarkAgentInteractivityUnsupported: the agent of the load's {node}
	// predates the interactivity constraint.
	ErrorBenchmarkAgentInteractivityUnsupported = "BENCHMARK_AGENT_INTERACTIVITY_UNSUPPORTED"
	// ErrorBenchmarkAgentEvidenceUnsupported: the agent of the load's {node} cannot
	// enforce the session completion constraint.
	ErrorBenchmarkAgentEvidenceUnsupported = "BENCHMARK_AGENT_EVIDENCE_UNSUPPORTED"
	// ErrorBenchmarkTargetInactive: the target deployment does not exist for the
	// caller, or is not active.
	ErrorBenchmarkTargetInactive = "BENCHMARK_TARGET_INACTIVE"
	// ErrorBenchmarkChatRequired: the target's model does not declare Chat
	// Completions, which every evaluation sends.
	ErrorBenchmarkChatRequired = "BENCHMARK_CHAT_REQUIRED"
	// ErrorBenchmarkLeaderNotRunning: no instance the evaluation could measure is
	// awake and running.
	ErrorBenchmarkLeaderNotRunning = "BENCHMARK_LEADER_NOT_RUNNING"
	// ErrorBenchmarkInstanceOrigin: a named instance was to be measured from
	// elsewhere than its own node.
	ErrorBenchmarkInstanceOrigin = "BENCHMARK_INSTANCE_ORIGIN"
	// ErrorBenchmarkNodeOriginNotAllowed: a caller outside the default tenant asked
	// for an evaluation, or a probe of its target, from a node; it runs them from
	// the server only (ADR 0136).
	ErrorBenchmarkNodeOriginNotAllowed = "BENCHMARK_NODE_ORIGIN_NOT_ALLOWED"
	// ErrorBenchmarkServerOriginUnavailable: the server cannot send the load to its
	// own gateway: it binds no port it can reach, or signs no credential.
	ErrorBenchmarkServerOriginUnavailable = "BENCHMARK_SERVER_ORIGIN_UNAVAILABLE"
	// ErrorBenchmarkPriorityClassGateway: a run names a request priority
	// class but its requests do not go through the gateway (an external
	// target, a node origin or a single instance), so no class applies.
	ErrorBenchmarkPriorityClassGateway = "BENCHMARK_PRIORITY_CLASS_GATEWAY"
)
