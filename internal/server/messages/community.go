package messages

// Community preview refusals and deployment blockers. The latter never
// turn a verified, importable file into a rejected import.
const (
	ErrorCommunityUnavailable = "COMMUNITY_UNAVAILABLE"
	ErrorCommunityRequest     = "COMMUNITY_IMPORT_INVALID"
	ErrorCommunityKey         = "IDEMPOTENCY_KEY_REQUIRED"
	ErrorCommunityIdempotency = "IDEMPOTENCY_CONFLICT"
	ErrorCommunityPreview     = "PREVIEW_INVALID"
	ErrorCommunityConsumed    = "PREVIEW_CONSUMED"
	ErrorCommunityRevision    = "REVISION_MISMATCH"
	ErrorCommunityRisks       = "RISK_ACK_REQUIRED"
	ErrorCommunityBlocked     = "DEPLOYMENT_BLOCKED"
	ErrorCommunityForbidden   = "COMMUNITY_PERMISSION_CHANGED"
	ErrorCommunityOffline     = "COMMUNITY_OFFLINE"
	ErrorCommunityReview      = "COMMUNITY_PREVIEW_REQUIRED"
	ErrorCommunityManaged     = "COMMUNITY_COPY_READ_ONLY"
	ErrorCommunityInUse       = "COMMUNITY_COPY_IN_USE"
	ErrorCommunityUpload      = "COMMUNITY_UPLOAD_INVALID"
	ErrorCommunityTooLarge    = "COMMUNITY_FILE_TOO_LARGE"
	ErrorCommunityInvalid     = "COMMUNITY_FILE_INVALID"
	ErrorCommunityUntrusted   = "COMMUNITY_UNTRUSTED"
	ErrorCommunityExpired     = "COMMUNITY_TRUST_EXPIRED"
	ErrorCommunityRevoked     = "COMMUNITY_REVOKED"
	ErrorCommunityChanged     = "COMMUNITY_RELEASE_CONFLICT"
	ErrorCommunityHardware    = "HARDWARE_INCOMPATIBLE"
	ErrorCommunityImage       = "IMAGE_MISSING"
	ErrorCommunityWeights     = "WEIGHTS_MISSING"
	ErrorCommunityPlacement   = "COMMUNITY_RESOURCES_SPLIT"
	ErrorCommunityDeploy      = "DEPLOYMENT_FORBIDDEN"
)

const (
	ErrorCommunityCatalogChanged = "COMMUNITY_CATALOG_CHANGED"
	ErrorCommunityLinkInvalid    = "COMMUNITY_LINK_INVALID"
	ErrorCommunityNotFound       = "COMMUNITY_PLAN_NOT_FOUND"
	ErrorCommunityDelisted       = "COMMUNITY_DELISTED"
)

const (
	// ErrorDeploymentEditRisk refuses an edit of a managed deployment that
	// adds high risks nobody confirmed; params: fields.
	ErrorDeploymentEditRisk = "DEPLOYMENT_EDIT_RISK_UNCONFIRMED"
	// ErrorDeploymentCloneManaged refuses a copy of a managed deployment.
	ErrorDeploymentCloneManaged = "DEPLOYMENT_CLONE_MANAGED"
)
