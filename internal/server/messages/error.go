package messages

import (
	"encoding/json"
	"errors"

	"gpuworks.ai/gpuworks/internal/proto"
)

// ProductError is a language-neutral API error. Fallback is an English message
// retained for older clients and scripts that only read the error field.
type ProductError struct {
	code     string
	params   map[string]any
	fallback string
	cause    error
}

// Product error codes shared by domain services and the API layer.
const (
	ErrorTemplateDockerBridgeUnsupported    = "TEMPLATE_DOCKER_BRIDGE_UNSUPPORTED"
	ErrorSleepEngineUnsupported             = "SLEEP_ENGINE_UNSUPPORTED"
	ErrorAgentUpgradeRequired               = "AGENT_UPGRADE_REQUIRED"
	ErrorLaunchFeaturesUnknown              = proto.ErrorLaunchFeaturesUnknown
	ErrorSleepTargetUnresolved              = "SLEEP_TARGET_UNRESOLVED"
	ErrorAcceleratorFeatureUnsupported      = proto.ErrorAcceleratorFeatureUnsupported
	ErrorAcceleratorDeviceSelectionRequired = proto.ErrorAcceleratorDeviceSelectionRequired
	// ErrorAcceleratorSMLimitUnsupported reports a compute/SM limit requested
	// on a vendor whose logical partition backend (if any) enforces GPU
	// memory only, such as AMD's amd-dgpu (ROCm enforces compute quotas in
	// hardware through HSA_CU_MASK, outside what a preloaded library can
	// verify; see docs/explanation/dgpu.md).
	ErrorAcceleratorSMLimitUnsupported = proto.ErrorAcceleratorSMLimitUnsupported

	// The experience environment's console (internal/experience) refuses
	// what would act on the host or leave the environment, and deployments
	// of any but its preloaded models ({models}).
	ErrorExperienceUnsupported       = "EXPERIENCE_UNSUPPORTED"
	ErrorExperienceModelNotPreloaded = "EXPERIENCE_MODEL_NOT_PRELOADED"
	// ErrorExperiencePortInUse: the experience environment's console port
	// ({port}) is held by another program.
	ErrorExperiencePortInUse = "EXPERIENCE_PORT_IN_USE"

	// Usage analytics queries (internal/server/analytics); params name
	// the field and say why.
	ErrorAnalyticsRangeInvalid = "ANALYTICS_RANGE_INVALID"
	ErrorAnalyticsRangeTooLong = "ANALYTICS_RANGE_TOO_LONG"
	ErrorAnalyticsTooManyCards = "ANALYTICS_TOO_MANY_CARDS"
	ErrorAnalyticsValueInvalid = "ANALYTICS_VALUE_INVALID"
	// ErrorCatalogFileValuedArgUnresolved reports a catalog spec that hands an
	// engine a file path no declaration inside the spec can supply - the
	// nano_v3_reasoning_parser.py defect, where the flag named a file that was
	// in no image, in no weights repository and in no asset, so the spec could
	// not start under any image. Raised only for the statically decidable
	// case; see inferencecatalog.validateFileValuedArguments for what the
	// check can and cannot see.
	ErrorCatalogFileValuedArgUnresolved = "CATALOG_FILE_VALUED_ARG_UNRESOLVED"
	// The CATALOG_METRICS_* codes report a spec's api.metrics declaration that
	// cannot be applied (inferenceapi/metrics.go): an endpoint that is not a
	// path, an inherit naming an engine without a built-in mapping, or a map
	// entry the collector could not honour. Params carry the entry's source
	// family and target metric.
	ErrorCatalogMetricsEndpointInvalid    = "CATALOG_METRICS_ENDPOINT_INVALID"
	ErrorCatalogMetricsInheritUnknown     = "CATALOG_METRICS_INHERIT_UNKNOWN"
	ErrorCatalogMetricsSourceInvalid      = "CATALOG_METRICS_SOURCE_INVALID"
	ErrorCatalogMetricsUnknownMetric      = "CATALOG_METRICS_UNKNOWN_METRIC"
	ErrorCatalogMetricsHistogramSelector  = "CATALOG_METRICS_HISTOGRAM_SELECTOR"
	ErrorCatalogMetricsHistogramScale     = "CATALOG_METRICS_HISTOGRAM_SCALE"
	ErrorCatalogMetricsNegativeScale      = "CATALOG_METRICS_NEGATIVE_SCALE"
	ErrorCatalogMetricsShadowedHistogram  = "CATALOG_METRICS_SHADOWED_HISTOGRAM"
	ErrorCatalogMetricsDuplicateSource    = "CATALOG_METRICS_DUPLICATE_SOURCE"
	ErrorCatalogMetricsFormatInvalid      = "CATALOG_METRICS_FORMAT_INVALID"
	ErrorCatalogMetricsJSONInherit        = "CATALOG_METRICS_JSON_INHERIT"
	ErrorCatalogMetricsJSONPathInvalid    = "CATALOG_METRICS_JSON_PATH_INVALID"
	ErrorCatalogMetricsJSONHistogram      = "CATALOG_METRICS_JSON_HISTOGRAM"
	ErrorCatalogMetricsJSONCompareCounter = "CATALOG_METRICS_JSON_COMPARE_COUNTER"
	ErrorCatalogMetricsPortInvalid        = "CATALOG_METRICS_PORT_INVALID"
	ErrorCatalogMetricsPortUndeclared     = "CATALOG_METRICS_PORT_UNDECLARED"
	ErrorCatalogMetricsPortUnreferenced   = "CATALOG_METRICS_PORT_UNREFERENCED"
	// ErrorCatalogRequestStats* report an api.request_stats entry the gateway
	// could not honour. Params carry the entry's reply path and target stat.
	ErrorCatalogRequestStatsPathInvalid   = "CATALOG_REQUEST_STATS_PATH_INVALID"
	ErrorCatalogRequestStatsUnknownStat   = "CATALOG_REQUEST_STATS_UNKNOWN_STAT"
	ErrorCatalogRequestStatsNegativeScale = "CATALOG_REQUEST_STATS_NEGATIVE_SCALE"
	ErrorCatalogRequestStatsDuplicatePath = "CATALOG_REQUEST_STATS_DUPLICATE_PATH"
	// ErrorCatalogInvalid is the code of a template document that failed
	// parsing or validation without a code of its own; the template evaluate
	// endpoint reports it so every issue has a code. The English fallback
	// and params.detail carry the parser's own text.
	ErrorCatalogInvalid = "CATALOG_INVALID"
	// ErrorCatalogShmBytesInvalid reports a catalog spec whose shm_bytes is
	// negative or above 16 TiB. Params: model, spec, shm_bytes, max_bytes.
	ErrorCatalogShmBytesInvalid = "CATALOG_SHM_BYTES_INVALID"
	// ErrorCatalogStartTimeoutInvalid reports a catalog spec whose
	// start_timeout_sec is outside the deployment start timeout bounds.
	// Params: model, spec, start_timeout_sec, min_sec, max_sec.
	ErrorCatalogStartTimeoutInvalid = "CATALOG_START_TIMEOUT_INVALID"
	// ErrorCatalogMountPathConflict reports two container paths of one catalog
	// spec (the model mount, a component mount_path, an asset unpack_to, a dir
	// mount_path) that are the same or nest. Params: model, spec, field, path,
	// other_field, other_path.
	ErrorCatalogMountPathConflict = "CATALOG_MOUNT_PATH_CONFLICT"
	// ErrorInferenceSpecTargetRequired reports a delete-spec request that did
	// not name both the owning model_id and the user spec to retire.
	ErrorInferenceSpecTargetRequired     = "INFERENCE_SPEC_TARGET_REQUIRED"
	ErrorDeploymentTemplateSelectionGone = "DEPLOYMENT_TEMPLATE_SELECTION_GONE"
	// A delete is blocked while a deployment pins its target or another
	// template mounts the model as a component.
	ErrorInferenceTemplateDeploymentReference = "INFERENCE_TEMPLATE_DEPLOYMENT_REFERENCE"
	ErrorInferenceSpecDeploymentReference     = "INFERENCE_SPEC_DEPLOYMENT_REFERENCE"
	ErrorInferenceTemplateMixedSources        = "INFERENCE_TEMPLATE_MIXED_SOURCES"
	ErrorInferenceTemplateComponentReference  = "INFERENCE_TEMPLATE_COMPONENT_REFERENCE"
	// ErrorInferenceTemplateModelRequired reports a missing model_id.
	ErrorInferenceTemplateModelRequired = "INFERENCE_TEMPLATE_MODEL_REQUIRED"
	// ErrorInferenceTemplateSpecSourceInvalid reports a spec_source filter that
	// is neither user nor upstream.
	ErrorInferenceTemplateSpecSourceInvalid = "INFERENCE_TEMPLATE_SPEC_SOURCE_INVALID"
	// ErrorMountTargetDuplicate reports two mounts claiming the same container
	// path. A deployer sees it when a hand-written mount row collides with one
	// the platform owns, such as the managed directory behind the KV disk tier.
	ErrorMountTargetDuplicate = "MOUNT_TARGET_DUPLICATE"
	// ErrorProviderCheckFailed reports a connection-test check that failed
	// without a more specific product code.
	ErrorProviderCheckFailed = "PROVIDER_CHECK_FAILED"
	// ErrorProviderEndpointInvalid reports a provider endpoint that is empty or
	// not a plain http(s) URL.
	ErrorProviderEndpointInvalid = "PROVIDER_ENDPOINT_INVALID"
	// ErrorProviderCredentialMissing reports a required credential field left
	// empty for a provider connection test.
	ErrorProviderCredentialMissing = "PROVIDER_CREDENTIAL_MISSING"
	// ErrorProviderDNSFailed reports a provider endpoint host that the
	// resolver cannot resolve.
	ErrorProviderDNSFailed = "PROVIDER_DNS_FAILED"
	// ErrorProviderTCPRefused reports a TCP connect actively refused by the
	// provider endpoint.
	ErrorProviderTCPRefused = "PROVIDER_TCP_REFUSED"
	// ErrorProviderTCPUnreachable reports a TCP connect that could not reach
	// the provider endpoint host or network.
	ErrorProviderTCPUnreachable = "PROVIDER_TCP_UNREACHABLE"
	// ErrorProviderTCPTimeout reports a TCP connect that timed out against the
	// provider endpoint.
	ErrorProviderTCPTimeout = "PROVIDER_TCP_TIMEOUT"
	// ErrorProviderTLSFailed reports a TLS handshake failure against the
	// provider endpoint.
	ErrorProviderTLSFailed = "PROVIDER_TLS_FAILED"
	// ErrorProviderProxyFailed reports a configured proxy the server cannot
	// use or reach on the way to the provider endpoint.
	ErrorProviderProxyFailed = "PROVIDER_PROXY_FAILED"
	// ErrorProviderClockSkew reports a local clock too far from the provider
	// endpoint's Date header.
	ErrorProviderClockSkew = "PROVIDER_CLOCK_SKEW"
	// ErrorProviderHTTPUnreachable reports a provider endpoint that did not
	// answer an HTTP request.
	ErrorProviderHTTPUnreachable = "PROVIDER_HTTP_UNREACHABLE"
	// ErrorProviderKindUnknown reports a connection-test request naming a
	// provider kind no registered driver implements.
	ErrorProviderKindUnknown = "PROVIDER_KIND_UNKNOWN"
	// ErrorProviderAuthFailed reports a provider that did not accept the
	// credentials when the driver made its credential validation call.
	ErrorProviderAuthFailed = "PROVIDER_AUTH_FAILED"
	// ErrorProviderTestUnavailable reports a connection test that could not
	// run to its end: the stored configuration cannot be read, its driver is
	// not registered, or the run outlived its deadline.
	ErrorProviderTestUnavailable = "PROVIDER_TEST_UNAVAILABLE"
	// ErrorShmBelowKVCPUTier reports a deployment whose own /dev/shm size is
	// smaller than the CPU KV tier it enables. The engine keeps the whole tier
	// in /dev/shm, so such a container can never start.
	ErrorShmBelowKVCPUTier = "SHM_BELOW_KV_CPU_TIER"
	// ErrorAscendV1CompatPreStart reports a preparation hook whose ordering or
	// image edits cannot be composed safely with the V1 compatibility patch.
	ErrorAscendV1CompatPreStart = "ASCEND_V1_COMPAT_PRE_START"
	// ErrorAscendCompatPreStartArgv reports argv preparation on any Ascend
	// compatibility overlay whose script is the only preparation form it can add.
	ErrorAscendCompatPreStartArgv = "ASCEND_COMPAT_PRE_START_ARGV"
	// ErrorPreStartScriptTooLarge reports a merged preparation script above the
	// agent's 64 KiB wrapper limit.
	ErrorPreStartScriptTooLarge = "PRE_START_SCRIPT_TOO_LARGE"
	// ErrorNoStoragePath reports two nodes that share no network allowed to
	// carry storage sync, so one cannot copy an image or model from the other.
	ErrorNoStoragePath = "NO_STORAGE_PATH"
	// ErrorComputeNetworkAcceleratorRequired: a node's accelerators run
	// their collectives across hosts on the cards' own ports, and the group
	// shares a network of another type.
	ErrorComputeNetworkAcceleratorRequired = "COMPUTE_NETWORK_ACCELERATOR_REQUIRED"
	// ErrorComputeNetworkNoCards: a node is on an accelerator network
	// without a usable card on it.
	ErrorComputeNetworkNoCards = "COMPUTE_NETWORK_NO_CARDS"
	// ErrorComputeNetworkCardUnavailable identifies the specific card that
	// falls outside the node's usable set on a direct network.
	ErrorComputeNetworkCardUnavailable = "COMPUTE_NETWORK_CARD_UNAVAILABLE"
	// ErrorComputeNetworkCardPair identifies missing reciprocal device endpoints.
	ErrorComputeNetworkCardPair = "COMPUTE_NETWORK_CARD_PAIR"
	// ErrorComputeNetworkRuntime: a node's container runtime cannot give a
	// container what the group's network needs.
	ErrorComputeNetworkRuntime      = "COMPUTE_NETWORK_RUNTIME"
	ErrorRankHostRDMA               = "RANK_HOST_RDMA_REQUIRED"
	ErrorRankComputeInterface       = "RANK_COMPUTE_INTERFACE_REQUIRED"
	ErrorRankTransportDevice        = "RANK_TRANSPORT_DEVICE_REQUIRED"
	ErrorRankTransportEnv           = "RANK_TRANSPORT_ENV_REQUIRED"
	ErrorLaunchTopologyMismatch     = "LAUNCH_TOPOLOGY_MISMATCH"
	ErrorLaunchTopologyUnverifiable = "LAUNCH_TOPOLOGY_UNVERIFIABLE"
	// ErrorTemplateSpecNameRequired asks a deployment to name the only kind
	// of profile that matches its hardware: one that requires explicit selection.
	ErrorTemplateSpecNameRequired = "TEMPLATE_SPEC_NAME_REQUIRED"
)

// Catalog warning codes: a template that imports, yet will not behave as its
// author most likely expects. Params carry model_id and spec (the spec name).
const (
	// WarningCatalogCallableMetricsUndeclared: a callable spec declares no
	// api.metrics, so the monitoring center has no engine metrics unless the
	// engine happens to export vLLM or SGLang metric names.
	WarningCatalogCallableMetricsUndeclared = "CATALOG_CALLABLE_METRICS_UNDECLARED"
	// WarningCatalogHealthEndpointUndeclared: a callable spec declares no
	// api.health_endpoint, so readiness is probed on the default /health.
	WarningCatalogHealthEndpointUndeclared = "CATALOG_HEALTH_ENDPOINT_UNDECLARED"
	// WarningCatalogCallableServedNameFixed: a callable spec passes a literal
	// --served-model-name instead of ${SERVED_MODEL_NAME}, so an engine that
	// checks the request's model rejects the deployment's served name. Params
	// also carry name, the literal it passes.
	WarningCatalogCallableServedNameFixed = "CATALOG_CALLABLE_SERVED_NAME_FIXED"
	// WarningCatalogDisplayProfileRetired: a spec still sets the retired
	// display_profile or gpus.display_target keys; they were ignored, and
	// the spec should carry display_name_zh_cn / display_name_en instead.
	WarningCatalogDisplayProfileRetired = "CATALOG_DISPLAY_PROFILE_RETIRED"
	// WarningCatalogModelConfigKeysIgnored: a model's model_config states
	// config.json keys this version does not use, a newer template's or
	// misspelt ones; they were ignored. Params carry model_id and keys (comma
	// separated), and no spec: the declaration belongs to the model.
	WarningCatalogModelConfigKeysIgnored = "CATALOG_MODEL_CONFIG_KEYS_IGNORED"
	// WarningCatalogPerformanceTradeoffsNotKept: a spec states
	// performance_tradeoffs. They were validated, but the platform reads these
	// reasons only from its built-in catalog, so the imported spec does not
	// keep them.
	WarningCatalogPerformanceTradeoffsNotKept = "CATALOG_PERFORMANCE_TRADEOFFS_NOT_KEPT"
	// WarningCatalogArgPassedThrough: a spec gives a parameter the platform
	// dictionary owns a value the dictionary cannot read (a newer engine
	// choice, another type). It is passed to the engine verbatim; the form
	// and the estimate do not see it. Params also carry flag, value and key.
	WarningCatalogArgPassedThrough = "CATALOG_ARG_PASSED_THROUGH"
)

// NewProductError constructs a structured product error while keeping empty
// parameter maps off the wire.
func NewProductError(code, fallback string, params map[string]any) *ProductError {
	if len(params) == 0 {
		params = nil
	}
	return &ProductError{code: code, fallback: fallback, params: params}
}

// WrapProductError preserves a sentinel or lower-level cause for errors.Is and
// errors.As while exposing a stable product error at the API boundary.
func WrapProductError(code, fallback string, params map[string]any, cause error) *ProductError {
	err := NewProductError(code, fallback, params)
	err.cause = cause
	return err
}

func (e *ProductError) Error() string          { return e.fallback }
func (e *ProductError) Code() string           { return e.code }
func (e *ProductError) Params() map[string]any { return e.params }
func (e *ProductError) Unwrap() error          { return e.cause }

// GatewayError is an error as the gateway's clients read one: the OpenAI
// error object, with the params its message was filled from for a client
// that renders the code in its own language.
type GatewayError struct {
	Message string         `json:"message"`
	Type    string         `json:"type"`
	Code    string         `json:"code"`
	Param   *string        `json:"param"`
	Params  map[string]any `json:"params,omitempty"`
}

// Body is the {"error": {...}} body of e, the one shape every error on the
// gateway's addresses has.
func (e GatewayError) Body() []byte {
	body, _ := json.Marshal(map[string]GatewayError{"error": e})
	return body
}

// GatewayBody is e in that shape, with typ as the OpenAI error type.
func (e *ProductError) GatewayBody(typ string) []byte {
	return GatewayError{Message: e.fallback, Type: typ, Code: e.code, Params: e.params}.Body()
}

// NoStoragePath is the product error for two nodes that share no network
// allowed to carry storage sync.
func NoStoragePath(source, target string) *ProductError {
	return NewProductError(ErrorNoStoragePath,
		"The source and target nodes share no network that may carry storage sync; download from the source instead, or let the management network carry storage sync on both nodes.",
		map[string]any{"source": source, "target": target})
}

// ErrPeerRelayBusy is temporary server admission pressure, never peer failure.
var ErrPeerRelayBusy = errors.New("peer relay is busy")

const ErrorPeerRelayBusy = "PEER_RELAY_BUSY"

func PeerRelayBusy() *ProductError {
	return WrapProductError(ErrorPeerRelayBusy, "Peer relay is busy; retry this transfer from the same source.", nil, ErrPeerRelayBusy)
}
