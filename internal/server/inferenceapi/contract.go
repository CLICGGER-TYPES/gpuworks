// Package inferenceapi owns the stable inference operation vocabulary shared
// by the executable catalog, deployment snapshots, proxy and Playground.
package inferenceapi

// Contract describes the HTTP service exposed by one executable inference
// spec. It is deliberately small: protocol details live in the operation
// registry rather than being copied into every catalog entry.
type Contract struct {
	HealthEndpoint string `yaml:"health_endpoint,omitempty" json:"health_endpoint,omitempty"`
	// HealthProbe is how readiness reads the health endpoint: empty wants
	// 200, HealthProbeResponds any answer below 500 (routes.go).
	HealthProbe string      `yaml:"health_probe,omitempty" json:"health_probe,omitempty"`
	Operations  []Operation `yaml:"operations" json:"operations"`
	// Routes are the engine's own HTTP interfaces outside the registered
	// operations (routes.go). Only a callable engine declares them.
	Routes []Route `yaml:"routes,omitempty" json:"routes,omitempty"`
	// ChatContinuousUsageStats declares whether the served chat endpoint accepts
	// stream_options.continuous_usage_stats. Omitted on older snapshots.
	ChatContinuousUsageStats *bool `yaml:"chat_continuous_usage_stats,omitempty" json:"chat_continuous_usage_stats,omitempty"`
	// TokenizerRef names a verified, commit-pinned tokenizer repository when
	// the served weights do not include an independent tokenizer vocabulary.
	// Benchmark auto resolution prefers an available node copy to this source.
	TokenizerRef string `yaml:"tokenizer_ref,omitempty" json:"tokenizer_ref,omitempty"`
	// Metrics is the engine's Prometheus endpoint and mapping (metrics.go).
	// It is observation, not serving: launch never reads it, and a deployment
	// takes it from its template's current spec rather than from its snapshot.
	Metrics *Metrics `yaml:"metrics,omitempty" json:"metrics,omitempty"`
	// RequestStats maps fields an engine writes into each reply onto the
	// platform's request stats (requeststats.go). Like Metrics it is
	// observation only and is read from the template's current spec.
	RequestStats MetricMap `yaml:"request_stats,omitempty" json:"request_stats,omitempty"`
}

// Operation selects one registered protocol and, when needed, overrides its
// standard endpoint or execution mode.
type Operation struct {
	RequestDefaults map[string]any `yaml:"request_defaults,omitempty" json:"request_defaults,omitempty"`
	Inputs          []InputField   `yaml:"inputs,omitempty" json:"inputs"`
	RequestEncoding string         `yaml:"request_encoding,omitempty" json:"request_encoding,omitempty"`
	Type            string         `yaml:"type" json:"type"`
	Endpoint        string         `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Mode            string         `yaml:"mode,omitempty" json:"mode,omitempty"`
	// ExampleInput supplies usage examples for text primary inputs and
	// declared inputs. Examples never rewrite actual requests.
	ExampleInput map[string]string `yaml:"example_input,omitempty" json:"example_input,omitempty"`
	// MaxReferenceImages is how many reference images an image edit accepts,
	// each sent as one more "image" part of the multipart request. Only
	// openai.image.edit takes it; unset means one (ReferenceImageLimit).
	MaxReferenceImages int `yaml:"max_reference_images,omitempty" json:"max_reference_images,omitempty"`
	// UserTurnKwargs describes arguments accepted per user turn by this spec.
	UserTurnKwargs *UserTurnKwargs `yaml:"user_turn_kwargs,omitempty" json:"user_turn_kwargs,omitempty"`
}

// ReferenceImageLimit is how many reference images a request of this operation
// may carry: the declared count for an image edit, one when it declares none,
// and zero for every other operation.
func (o Operation) ReferenceImageLimit() int {
	if o.Type != OperationImageEdit {
		return 0
	}
	if o.MaxReferenceImages > 0 {
		return o.MaxReferenceImages
	}
	return 1
}

// DefaultsInput contains catalog facts that may safely select standard engine
// operations when a spec does not need a special API declaration.
type DefaultsInput struct {
	Engine string
}

// EffectiveContract returns an explicit normalized contract, or conservative
// standard operations for ordinary vLLM/SGLang catalog models. Generation
// models must declare their concrete image/video/audio operation because their
// product category alone does not identify an endpoint.
func EffectiveContract(explicit *Contract, input DefaultsInput) (Contract, error) {
	_ = input
	if explicit != nil {
		copy := *explicit
		copy.Operations = append([]Operation(nil), explicit.Operations...)
		return NormalizeContract(copy)
	}

	return Contract{HealthEndpoint: "/health", Operations: []Operation{}}, nil
}

// CheckOperation selects the operation for a deployment's health check.
// Prefer rerank over chat because a reranker's chat template can require
// both a query and a document. Without chat, keep the usual priority.
func (c Contract) CheckOperation() (Operation, bool) {
	if chat, ok := c.operation(OperationChat); ok {
		if rerank, ok := c.operation(OperationRerank); ok {
			return rerank, true
		}
		return chat, true
	}
	for _, want := range []string{OperationCompletions, OperationEmbeddings, OperationDecide, OperationRerank} {
		if op, ok := c.operation(want); ok {
			return op, true
		}
	}
	return Operation{}, false
}

func (c Contract) operation(kind string) (Operation, bool) {
	for _, op := range c.Operations {
		if op.Type == kind {
			return op, true
		}
	}
	return Operation{}, false
}
