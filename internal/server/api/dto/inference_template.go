package dto

import (
	"encoding/json"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// InferenceTemplatePage is one page of GET /api/v1/inference-templates.
type InferenceTemplatePage = ListPage[InferenceTemplate]

// InferenceDetectedSupport is a read-only projection of catalog rules onto
// detected hardware. Raw unsupported rules remain separately available.
type InferenceDetectedSupport struct {
	PreferredEngine string                     `json:"preferred_engine"`
	Warnings        []InferenceDetectedWarning `json:"warnings"`
}
type InferenceDetectedWarning struct {
	Reason               string `json:"reason"`
	Quantization         string `json:"quantization,omitempty"`
	AlternativeAvailable bool   `json:"alternative_available"`
}

// InferenceTemplateDetail carries the authenticated caller's available actions.
// The delete transaction still checks live references when the action runs.
type InferenceTemplateDetail struct {
	InferenceTemplate
	CanDelete     bool `json:"can_delete"`
	CanDeleteSpec bool `json:"can_delete_spec,omitempty"`
}

type InferenceTemplate struct {
	CanExport        bool `json:"can_export,omitempty"`
	ExportSingleOnly bool `json:"export_single_only,omitempty"`

	DetectedSupport   *InferenceDetectedSupport `json:"detected_support,omitempty"`
	ID                uint                      `json:"id"`
	ModelID           string                    `json:"model_id"`
	DisplayTitle      string                    `json:"display_title,omitempty"`
	ParameterCount    string                    `json:"parameter_count,omitempty"`
	Architecture      string                    `json:"architecture,omitempty"`
	InputModalities   []string                  `json:"input_modalities,omitempty"`
	ReadmeZHCN        string                    `json:"readme_zh_cn,omitempty"`
	ReadmeEN          string                    `json:"readme_en,omitempty"`
	ReadmeZHCNContent string                    `json:"readme_zh_cn_content,omitempty"`
	ReadmeENContent   string                    `json:"readme_en_content,omitempty"`
	ContextLength     int64                     `json:"context_length,omitempty"`
	ReleaseDate       string                    `json:"release_date,omitempty"`
	Source            string                    `json:"source"`
	Unsupported       []InferenceUnsupported    `json:"unsupported,omitempty"`
	Specs             []InferenceSpecDTO        `json:"specs"`
	// MasterState says whether the model's own files are in place for the
	// registered models its specs' weight sources offer, by the rule the
	// deploy form's model choices show: TemplateMasterPresent,
	// TemplateMasterAbsent or TemplateMasterUnregistered. Only the list sets
	// it; the detail and the create answer leave it out.
	MasterState string `json:"master_state,omitempty"`
}

// The values of InferenceTemplate.MasterState.
const (
	// TemplateMasterPresent: a registered model a spec's weight source offers
	// has a ready copy on a node or in a shared storage.
	TemplateMasterPresent = "present"
	// TemplateMasterAbsent: such models are registered, none has a ready copy.
	TemplateMasterAbsent = "absent"
	// TemplateMasterUnregistered: no registered model serves any of them.
	TemplateMasterUnregistered = "unregistered"
)

// InferencePDRoleShape is one role of a PD-only spec's layout: one
// instance's TP and PP, the nodes it spans and the cards it takes on each,
// and how many instances a deployment starts with.
type InferencePDRoleShape struct {
	TP          int `json:"tp"`
	PP          int `json:"pp"`
	Nodes       int `json:"nodes"`
	GPUsPerNode int `json:"gpus_per_node"`
	Units       int `json:"units"`
}

type InferencePDPolicy struct {
	Fallback      string `json:"fallback,omitempty"`
	KVLoadFailure string `json:"kv_load_failure,omitempty"`
}

type InferenceMultiNode struct {
	Nodes    int `json:"nodes"`
	TP       int `json:"tp"`
	PP       int `json:"pp,omitempty"`
	Replicas int `json:"replicas,omitempty"`
}

type InferenceSpecDTO struct {
	CatalogChannel string `json:"catalog_channel,omitempty"`
	CatalogVersion string `json:"catalog_version,omitempty"`

	PDPolicy  *InferencePDPolicy  `json:"pd_policy,omitempty"`
	MultiNode *InferenceMultiNode `json:"multi_node,omitempty"`
	// PDMode is set on a spec deployed only as PD in that mode.
	PDMode string `json:"pd_mode,omitempty"`
	// PDRoles is the layout a PD-only spec is written for, by role: the
	// deploy form's starting roles and instances. Omitted when none.
	PDRoles map[string]InferencePDRoleShape `json:"pd_roles,omitempty"`
	// ManualCommand is the shell script a deployment of the spec runs as its
	// manual command unless the request states its own. Omitted when none.
	ManualCommand      string         `json:"manual_command,omitempty"`
	ID                 uint           `json:"id"`
	Source             string         `json:"source"`
	Name               string         `json:"name"`
	DisplayNameZHCN    string         `json:"display_name_zh_cn,omitempty"` // human-written name; the client shows the one for its locale
	DisplayNameEN      string         `json:"display_name_en,omitempty"`
	Scenario           string         `json:"scenario,omitempty"`
	Engine             string         `json:"engine"`
	Image              string         `json:"image"`
	Quantization       string         `json:"quantization,omitempty"`
	WeightSources      []WeightSource `json:"weight_sources"`
	WeightBytes        int64          `json:"weight_bytes,omitempty"`
	RuntimeWeightBytes int64          `json:"runtime_weight_bytes,omitempty"`
	ShmBytes           int64          `json:"shm_bytes,omitempty"`         // the /dev/shm size the engine needs; omitted when the spec states none
	MemlockUnlimited   bool           `json:"memlock_unlimited,omitempty"` // the engine needs unlimited locked memory; omitted when false
	StartTimeoutSec    int            `json:"start_timeout_sec,omitempty"` // the instance start timeout the spec states; omitted when none
	// CPULimitMillis and MemoryLimitBytes are the template layer of the
	// container limits (ADR 0121): -1 no limit, a positive amount the limit;
	// omitted when the spec states none and the site default applies.
	CPULimitMillis   int64 `json:"cpu_limit_millis,omitempty"`
	MemoryLimitBytes int64 `json:"memory_limit_bytes,omitempty"`
	// DockerArgs are extra docker run options the spec's engine needs, applied
	// before the deployment's own docker_args. Omitted when none.
	DockerArgs     []string          `json:"docker_args,omitempty"`
	GPUs           GPUPredicate      `json:"gpus"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	PreStartArgv   []string          `json:"pre_start_argv,omitempty"`
	PreStartScript string            `json:"pre_start_script,omitempty"`
	Assets         []InferenceAsset  `json:"assets,omitempty"`
	Entrypoint     []string          `json:"entrypoint,omitempty"`
	// EngineDecidesParamKeys are the dictionary keys whose default this spec's
	// launch leaves to the engine (deploy.EngineDecidesParameterKeys): the form
	// starts them at automatic. Derived by the engine adapter; catalog authors
	// do not maintain a parallel capability list.
	EngineDecidesParamKeys []string         `json:"engine_decides_param_keys,omitempty"`
	Placement              *Placement       `json:"placement,omitempty"`
	API                    *APIContract     `json:"api,omitempty"`
	Components             []ModelComponent `json:"components,omitempty"`

	// ImageSources are further references the template offers for pulling Image,
	// preferred first; Image itself is tried after them (ADR 0038).
	ImageSources []string `json:"image_sources,omitempty"`
	// Dirs are the writable host directories the platform keeps for a
	// deployment of the spec on every node (ADR 0077). Omitted when none.
	Dirs []InferenceManagedDir `json:"dirs,omitempty"`
}

// InferenceManagedDir is one writable directory a spec declares.
type InferenceManagedDir struct {
	Name       string `json:"name"`
	MountPath  string `json:"mount_path"`
	LimitBytes int64  `json:"limit_bytes"`
	Retain     string `json:"retain"`
}

type InferenceAsset struct {
	File      string `json:"file"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	UnpackTo  string `json:"unpack_to,omitempty"`
}

type Placement struct {
	Language     string `json:"language"`
	Resolver     string `json:"resolver"`
	MaxNodes     int    `json:"max_nodes,omitempty"`
	DockerBridge bool   `json:"docker_bridge,omitempty"`
}

type APIContract struct {
	ChatContinuousUsageStats *bool          `json:"chat_continuous_usage_stats,omitempty"`
	HealthEndpoint           string         `json:"health_endpoint,omitempty"`
	HealthProbe              string         `json:"health_probe,omitempty"`
	Operations               []APIOperation `json:"operations"`
	Routes                   []APIRoute     `json:"routes,omitempty"`
	Metrics                  *APIMetrics    `json:"metrics,omitempty"`
	// RequestStats is api.request_stats: reply field path to request stat
	// name, or {"to": name, "scale": factor} when it scales.
	RequestStats inferenceapi.MetricMap `json:"request_stats,omitempty"`
}

// APIRoute is one custom HTTP route declared by a callable spec (ADR 0139).
type APIRoute struct {
	Name     string                `json:"name"`
	Path     string                `json:"path"`
	Upstream string                `json:"upstream,omitempty"`
	Methods  []string              `json:"methods"`
	Example  *inferenceapi.Example `json:"example,omitempty"`
}

// APIMetrics is a spec's api.metrics: the engine's Prometheus endpoint and how
// its families map onto platform inference metrics. A map value is the
// metric's short name, or {"to": name, "scale": factor} when it is scaled;
// the editor writes it back as it reads it.
type APIMetrics struct {
	Endpoint string `json:"endpoint,omitempty"`
	// Port is "separate" when the endpoint listens on a port of its own that
	// the platform reserves for the instance; absent means the API port.
	Port    string                     `json:"port,omitempty"`
	Format  string                     `json:"format,omitempty"`
	Inherit string                     `json:"inherit,omitempty"`
	Map     map[string]json.RawMessage `json:"map,omitempty"`
}

type APIOperation struct {
	Type             string                       `json:"type"`
	Endpoint         string                       `json:"endpoint"`
	Mode             string                       `json:"mode"`
	RequestEncodings []string                     `json:"request_encodings"`
	Renderer         string                       `json:"renderer"`
	Response         string                       `json:"response"`
	Async            *inferenceapi.AsyncLifecycle `json:"async,omitempty"`
	Example          *inferenceapi.Example        `json:"example,omitempty"`
}

type ModelComponent struct {
	Name        string          `json:"name"`
	Role        string          `json:"role"`
	ModelID     string          `json:"model_id,omitempty"`
	Weights     ComponentWeight `json:"weights"`
	WeightBytes int64           `json:"weight_bytes"`
	MountPath   string          `json:"mount_path"`
}

type ComponentWeight struct {
	Quantization string         `json:"quantization,omitempty"`
	Sources      []WeightSource `json:"sources"`
}

type WeightSource struct {
	Provider  string `json:"provider"`
	RepoID    string `json:"repo_id"`
	Revision  string `json:"revision,omitempty"`
	Subfolder string `json:"subfolder,omitempty"`
}

type GPUPredicate struct {
	Vendor string `json:"vendor"`
	CC     string `json:"cc,omitempty"`
	Name   string `json:"name,omitempty"`
	ArchID string `json:"arch_id,omitempty"`
}

type InferenceUnsupported struct {
	GPUs         GPUPredicate `json:"gpus"`
	Quantization string       `json:"quantization,omitempty"`
	Reason       string       `json:"reason"`
}

type InferenceTemplateIndex struct {
	// Only a related_to lookup carries the resolved original key.
	ModelKey string                       `json:"model_key,omitempty"`
	Hardware []DetectedTemplateChip       `json:"hardware,omitempty"`
	Items    []InferenceTemplateIndexItem `json:"items"`
}

type InferenceTemplateIndexItem struct {
	ID           uint                      `json:"id"`
	ModelID      string                    `json:"model_id"`
	DisplayTitle string                    `json:"display_title,omitempty"`
	Source       string                    `json:"source"`
	Engines      []string                  `json:"engines"`
	Scenarios    []string                  `json:"scenarios"`
	Profiles     []InferenceProfileSummary `json:"profiles"`
}

// InferenceProfileSummary is the compact, hardware-filterable representation
// used by the deployment wizard before a full template detail is selected.
type InferenceProfileSummary struct {
	ContextLength      int64          `json:"context_length,omitempty"`
	WeightSources      []WeightSource `json:"weight_sources,omitempty"`
	DetectedCompatible *bool          `json:"detected_compatible,omitempty"`
	Source             string         `json:"source"`
	Name               string         `json:"name"`
	DisplayNameZHCN    string         `json:"display_name_zh_cn,omitempty"`
	DisplayNameEN      string         `json:"display_name_en,omitempty"`
	Scenario           string         `json:"scenario,omitempty"`
	Engine             string         `json:"engine"`
	Image              string         `json:"image,omitempty"`
	Quantization       string         `json:"quantization,omitempty"`
	WeightBytes        int64          `json:"weight_bytes,omitempty"`
	WeightRepoIDs      []string       `json:"weight_repo_ids,omitempty"`
	GPUs               GPUPredicate   `json:"gpus"`
}

type InferenceTemplateOrganizations struct {
	Items []InferenceTemplateOrganization `json:"items"`
}

type InferenceTemplateOrganization struct {
	Organization string `json:"organization"`
	Models       int64  `json:"models"`
}

type InferenceTemplateSummary struct {
	Deployable int64 `json:"deployable"`
	Models     int64 `json:"models"`
}

type TemplateChipArchitecturePreset struct {
	ID           string   `json:"id"`
	Architecture string   `json:"architecture"`
	Value        string   `json:"value"`
	Examples     []string `json:"examples,omitempty"`
}

type TemplateChipVendorProfile struct {
	Vendor           string                           `json:"vendor"`
	ExtraField       string                           `json:"extra_field,omitempty"`
	ExtraRequired    bool                             `json:"extra_required,omitempty"`
	AllowManualExtra bool                             `json:"allow_manual_extra,omitempty"`
	Presets          []TemplateChipArchitecturePreset `json:"presets,omitempty"`
}

type TemplateChip struct {
	Key          string   `json:"key"`
	Vendor       string   `json:"vendor"`
	Name         string   `json:"name"`
	DisplayName  string   `json:"display_name"`
	CC           float64  `json:"cc,omitempty"`
	Category     string   `json:"category"`
	Architecture string   `json:"architecture"`
	ArchID       string   `json:"arch_id,omitempty"`
	Aliases      []string `json:"aliases,omitempty"`
}

type DetectedTemplateChip struct {
	Key          string `json:"key"`
	Vendor       string `json:"vendor"`
	Name         string `json:"name"`
	DisplayName  string `json:"display_name,omitempty"`
	CC           string `json:"cc,omitempty"`
	ArchID       string `json:"arch_id,omitempty"`
	Architecture string `json:"architecture,omitempty"`
}

type TemplateChipMatchPreview struct {
	Models     int64 `json:"models"`
	Deployable int64 `json:"deployable"`
}

type TemplateChipResolution struct {
	Status            string                      `json:"status"`
	Chip              *DetectedTemplateChip       `json:"chip,omitempty"`
	SuggestedChip     *TemplateChip               `json:"suggested_chip,omitempty"`
	SuggestedVendor   string                      `json:"suggested_vendor,omitempty"`
	SuggestedDetected bool                        `json:"suggested_detected,omitempty"`
	MatchPreview      *TemplateChipMatchPreview   `json:"match_preview,omitempty"`
	FieldErrors       map[string]string           `json:"field_errors,omitempty"`
	VendorProfiles    []TemplateChipVendorProfile `json:"vendor_profiles,omitempty"`
}

// InferenceTemplateEvaluation is the answer of POST /inference-templates/evaluate:
// what an import of the same body would find, without writing anything. Valid
// is true exactly when Errors is empty.
type InferenceTemplateEvaluation struct {
	Valid    bool             `json:"valid"`
	Errors   []messages.Issue `json:"errors"`
	Warnings []messages.Issue `json:"warnings"`
}

// InferenceTemplateImportResult is the answer of POST /inference-templates/import.
// Warnings is the same list evaluate returns for the imported models and is
// left out when empty.
type InferenceTemplateImportResult struct {
	ModelID       string           `json:"model_id,omitempty"`
	Models        int              `json:"models"`
	PackageDigest string           `json:"package_digest"`
	Warnings      []messages.Issue `json:"warnings,omitempty"`
}

type TemplateChannels struct {
	Channels       []string `json:"channels"`
	DefaultChannel string   `json:"default_channel"`
}

type OnlineTemplateList = List[OnlineTemplateSpec]

// OnlineTemplates lists the compatible specs in the signed publication.
type OnlineTemplates struct {
	Channel string `json:"channel"`
	OnlineTemplateList
	CanImport     bool   `json:"can_import"`
	Version       string `json:"version"`
	PackageDigest string `json:"package_digest"`
}

type OnlineTemplateSpec struct {
	ModelID         string `json:"model_id"`
	SpecName        string `json:"spec_name"`
	DisplayNameZHCN string `json:"display_name_zh_cn,omitempty"`
	DisplayNameEN   string `json:"display_name_en,omitempty"`
	Engine          string `json:"engine"`
}

type OnlineTemplateImported struct {
	Channel    string `json:"channel"`
	TemplateID uint   `json:"template_id"`
	SpecName   string `json:"spec_name"`
	Version    string `json:"version"`
}
