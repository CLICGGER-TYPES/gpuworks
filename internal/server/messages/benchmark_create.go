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
)
