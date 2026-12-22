package dto

import "time"

const CommunityMaxArtifactBytes = 16_000_000

// CommunityResolveLinkRequest is only for local parsing. Its response is
// CommunityRelease. Neither a detail nor a preview request accepts a URL.
type CommunityResolveLinkRequest struct {
	Link string `json:"link"`
}

// CommunityRelease identifies a version at a configured Hub. The hub value
// is a local alias. Never treat it as a URL supplied by the browser.
type CommunityRelease struct {
	Hub       string `json:"hub"`
	PlanID    string `json:"plan_id"`
	ReleaseID string `json:"release_id"`
}

type CommunityPlan struct {
	CommunityRelease
	PublisherID string `json:"publisher_id"`
	Source      string `json:"source"`
	ModelKey    string `json:"model_key"`
	SpecName    string `json:"spec_name"`
	Version     string `json:"version"`
	ManifestSHA string `json:"manifest_sha"`
	FileSHA     string `json:"file_sha"`
}

type CommunityPlans struct {
	List[CommunityPlan]
	LastVerifiedAt *time.Time `json:"last_verified_at"`
}

// CommunityCatalogAccess is derived from the active server session. It
// is never populated by decoding a request or sent to the Hub.
type CommunityCatalogAccess struct {
	ReadConfiguration                     bool `json:"-"`
	Account                               uint `json:"-"`
	Nodes, Images, Models, Deploy, Manage bool `json:"-"`
}

// Online catalog contract. It is separate from CommunityPlans (the original
// unpaged response) and CommunityPreview (the only DTO carrying a ticket).
type CommunityCatalogQuery struct {
	ModelKey       string `json:"model_key,omitempty"`
	Hub            string `json:"hub,omitempty"`
	Q              string `json:"q,omitempty"`
	Source         string `json:"source,omitempty"`
	Engine         string `json:"engine,omitempty"`
	GPU            string `json:"gpu,omitempty"`
	CompatibleOnly bool   `json:"compatible_only,omitempty"`
	Limit          int    `json:"limit"`
	Cursor         string `json:"cursor,omitempty"`
	IndexRevision  int64  `json:"index_revision,omitempty"`
}

type CommunityGPU struct {
	Vendor string `json:"vendor"`
	Name   string `json:"name,omitempty"`
	CC     string `json:"cc,omitempty"`
	ArchID string `json:"arch_id,omitempty"`
}

type CommunityExclusion struct {
	GPUs         CommunityGPU `json:"gpus"`
	Quantization string       `json:"quantization,omitempty"`
	Reason       string       `json:"reason"`
}

// Local checks are informational. Only a successful model check matches the
// compatible_only list filter. No inventory or node identifiers are exposed.
type CommunityFit struct {
	State  string            `json:"state"` // match, mismatch, unknown
	Code   string            `json:"code"`
	Params map[string]string `json:"params,omitempty"`
}

type CommunityLocalVersion struct {
	CopyID    string `json:"copy_id"`
	ReleaseID string `json:"release_id"`
	Version   string `json:"version"`
	Revision  int64  `json:"revision"`
}

// CommunityReleaseSummary excludes fields available only in a signed index.
type CommunityReleaseSummary struct {
	CommunityPlan
	ConfigSHA     string `json:"config_sha"`
	Format        string `json:"format"`
	Size          int64  `json:"size"`
	RiskCount     int    `json:"risk_count"`
	HighRiskCount int    `json:"high_risk_count"`
	// Derived by this cluster, never read from the Hub.
	Local        *CommunityLocalVersion `json:"local"`
	InstallState string                 `json:"install_state"` // not_imported, imported, update_available, unknown
	GPUMatch     CommunityFit           `json:"gpu_match"`
}

type CommunityCatalogItem struct {
	CommunityReleaseSummary
	TitleZH      string               `json:"title_zh"`
	TitleEN      string               `json:"title_en"`
	Engine       string               `json:"engine"`
	Quantization string               `json:"quantization"`
	GPUs         CommunityGPU         `json:"gpus"`
	Unsupported  []CommunityExclusion `json:"unsupported,omitempty"`
	Recommended  bool                 `json:"recommended"`
}

type CommunityCatalogPage struct {
	Items          []CommunityCatalogItem `json:"items"`
	Engines        []string               `json:"engines,omitempty"`
	Total          int                    `json:"total"`
	IndexRevision  int64                  `json:"index_revision"`
	Page           int                    `json:"page,omitempty"`
	PreviousCursor *string                `json:"previous_cursor,omitempty"`
	NextCursor     *string                `json:"next_cursor"`
	LastCursor     *string                `json:"last_cursor,omitempty"`
	LastVerifiedAt *time.Time             `json:"last_verified_at"`
	Expired        bool                   `json:"expired"`
	SyncFailed     bool                   `json:"sync_failed,omitempty"`
}

// Unsigned display fields, joined only after checking all three IDs.
type CommunityDisplay struct {
	EvidenceSummary string `json:"evidence_summary"`
	PlanID          string `json:"plan_id"`
	ReleaseID       string `json:"release_id"`
	PublisherID     string `json:"publisher_id"`
	PublisherName   string `json:"publisher_name"`
	GuideZH         string `json:"guide_zh"`
	GuideEN         string `json:"guide_en"`
	License         string `json:"license"`
	GPUCount        *int   `json:"gpu_count"`
	MinVRAMGB       *int   `json:"min_vram_gb"`
}

type CommunityChecks struct {
	CardCount            CommunityFit `json:"card_count"`
	VRAM                 CommunityFit `json:"vram"`
	Image                CommunityFit `json:"image"`
	Weights              CommunityFit `json:"weights"`
	Placement            CommunityFit `json:"placement"`
	DeploymentPermission CommunityFit `json:"deployment_permission"`
}

const (
	CommunityResolutionCatalog = "catalog"
	CommunityResolutionRelease = "release"
)

// CommunityResolvedDetail is a closed union. A direct read cannot serialize
// empty catalog fields as if they had been authenticated by the Hub.
type CommunityResolvedDetail interface {
	communityResolvedDetail()
}

func (CommunityPlanDetail) communityResolvedDetail()    {}
func (CommunityReleaseDetail) communityResolvedDetail() {}

// CommunityPlanDetail is backed by a verified catalog row. Existing responses
// identify this shape by index_revision alone.
type CommunityPlanDetail struct {
	CommunityCatalogItem
	ResolutionSource string     `json:"resolution_source,omitempty"`
	IndexRevision    int64      `json:"index_revision"`
	LastVerifiedAt   *time.Time `json:"last_verified_at"`
	CommunityDetailFields
}

// CommunityReleaseDetail cannot carry an index revision or a GPU selector.
// Its verification time refers to the live release, never to the catalog.
type CommunityReleaseDetail struct {
	CommunityReleaseSummary
	ResolutionSource string    `json:"resolution_source"`
	LastVerifiedAt   time.Time `json:"last_verified_at"`
	CommunityDetailFields
}

type CommunityDetailFields struct {
	YAML                  string                `json:"yaml,omitempty"`
	Display               *CommunityDisplay     `json:"display"`
	Image                 string                `json:"image"`
	Weights               string                `json:"weights"`
	Args                  []string              `json:"args"`
	PreStartScript        string                `json:"pre_start_script"`
	MinClientCapabilities []string              `json:"min_client_capabilities"`
	Files                 []CommunityFile       `json:"files"`
	Risks                 []CommunityRisk       `json:"risks"`
	Diff                  []CommunityDifference `json:"diff"`
	Checks                CommunityChecks       `json:"checks"`
}

type CommunityRisk struct {
	ID        string `json:"id"`
	Level     string `json:"level"`
	Code      string `json:"code"`
	FieldPath string `json:"field_path"`
	Value     string `json:"value"`
}

type CommunityFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type CommunityDifference struct {
	Field string `json:"field"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// ExpectedLocalReleaseID is explicitly null on first import. The server
// binds the copy revision and file digest to the single-use preview token.
type CommunityPreview struct {
	YAML string `json:"yaml,omitempty"`
	CommunityPlan
	// Online response header only. Never trust a caller to select this path.
	ResolutionSource       string                `json:"-"`
	Format                 string                `json:"format"`
	Image                  string                `json:"image"`
	Weights                string                `json:"weights"`
	Files                  []CommunityFile       `json:"files"`
	LastVerifiedAt         *time.Time            `json:"last_verified_at"`
	RevocationsStale       bool                  `json:"revocations_stale"`
	ExpiresAt              time.Time             `json:"expires_at"`
	PreviewToken           string                `json:"preview_token"`
	ExpectedLocalReleaseID *string               `json:"expected_local_release_id"`
	Diff                   []CommunityDifference `json:"diff"`
	Risks                  []CommunityRisk       `json:"risks"`
	Blockers               []string              `json:"blockers"`
	CanImport              bool                  `json:"can_import"`
	CanDeploy              bool                  `json:"can_deploy"`
}

// CommunityImport is the JSON body online or the metadata part alongside
// the original file offline. Intent never authorizes a deployment.
type CommunityImport struct {
	PreviewToken           string   `json:"preview_token"`
	ExpectedLocalReleaseID *string  `json:"expected_local_release_id"`
	AcceptedRiskIDs        []string `json:"accepted_risk_ids"`
	Intent                 string   `json:"intent"`
}

type CommunityImportResult struct {
	TemplateID    uint   `json:"template_id,omitempty"`
	LocalSpecName string `json:"local_spec_name,omitempty"`
	StageID       string `json:"stage_id,omitempty"`
	CopyID        string `json:"copy_id"`
	ReleaseID     string `json:"release_id"`
	Reused        bool   `json:"reused"`
	Next          string `json:"next"`
}

type CommunityUpdate struct {
	ReleaseID string `json:"release_id"`
	Version   string `json:"version"`
}

type CommunityCopy struct {
	Update    *CommunityUpdate `json:"update,omitempty"`
	Revoked   bool             `json:"revoked,omitempty"`
	CanDeploy bool             `json:"can_deploy"`
	Files     []CommunityFile  `json:"files,omitempty"`
	Risks     []CommunityRisk  `json:"risks,omitempty"`
	YAML      string           `json:"yaml,omitempty"`
	Image     string           `json:"image,omitempty"`
	Weights   string           `json:"weights,omitempty"`
	CommunityPlan
	TemplateID    uint   `json:"template_id"`
	LocalSpecName string `json:"local_spec_name"`
	CopyID        string `json:"copy_id"`
	Revision      int64  `json:"revision"`
}

type CommunityCloneResult struct {
	TemplateID int64  `json:"template_id"`
	SpecName   string `json:"spec_name"`
}

// CommunityCheck accompanies a successful deployment evaluation for a
// managed spec. It is independent of the import preview and download grant.
type CommunityCheck struct {
	CommunityRelease
	Token              string          `json:"token"`
	Source             string          `json:"source"`
	EffectiveConfigSHA string          `json:"effective_config_sha"`
	Risks              []CommunityRisk `json:"risks"`
}

// CommunityConfirmation keeps the explicit empty acknowledgement distinct
// from a missing header. The handler rejects duplicate header lines.
type CommunityConfirmation struct {
	IdempotencyKey string
	Token          string
	AcceptedRisks  string
}
