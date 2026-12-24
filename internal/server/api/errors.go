package api

import (
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// API product error codes. Their English fallbacks stay at the call site so
// old clients receive an actionable error string; the UI translates the stable
// code and params from common.json.
const (
	// ErrorResponseEncodingFailed: a response's data could not be encoded
	// as JSON, so the server answered this error instead.
	ErrorResponseEncodingFailed   = "RESPONSE_ENCODING_FAILED"
	ErrorAgentUpgradeRefused      = "AGENT_UPGRADE_REFUSED"
	ErrorModelCacheRetryBlocked   = "MODEL_CACHE_RETRY_BLOCKED"
	ErrorNodeLabelsInvalid        = "NODE_LABELS_INVALID"
	ErrorNodeRPCUnavailable       = messages.ErrorNodeRPCUnavailable
	ErrorNodeOffline              = messages.ErrorNodeOffline
	ErrorNodeSchedulable          = messages.ErrorNodeSchedulable
	ErrorNodeRuntimeInvalid       = "NODE_RUNTIME_INVALID"
	ErrorNodeRuntimeKube          = "NODE_RUNTIME_KUBE_NODE" // a Kubernetes node's runtime is its cluster's, not a choice
	ErrorNodeDeleteForceInvalid   = "NODE_DELETE_FORCE_INVALID"
	ErrorNodeAcceleratorInvalid   = "NODE_ACCELERATOR_INVALID"
	ErrorNodeAcceleratorNotOnHost = "NODE_ACCELERATOR_NOT_ON_HOST"
	// ErrorTerminalAccessEnded ends a web terminal whose caller may no longer
	// open it (the sign-in was revoked or expired, or the role lost the
	// terminal permission) while the session ran (sent in the exit message).
	ErrorTerminalAccessEnded = "TERMINAL_ACCESS_ENDED"
	// ErrorTerminalAccessUnchecked ends a web terminal whose caller's access
	// the server could not re-check (the store did not answer), so the session
	// ended without a refusal (sent in the exit message).
	ErrorTerminalAccessUnchecked = "TERMINAL_ACCESS_UNCHECKED"
	// ErrorTerminalAgentDisconnected ends a web terminal whose stream from
	// the node's agent was cut under the shell (sent in the exit message).
	ErrorTerminalAgentDisconnected = "TERMINAL_AGENT_DISCONNECTED"
	// ErrorTerminalInputFailed ends a web terminal whose shell stopped
	// taking input on the node (sent in the exit message).
	ErrorTerminalInputFailed = "TERMINAL_INPUT_FAILED"
	// ErrorCardNotOwned answers an operator making schedulable a card that is
	// not the node's to use (lent to a virtual machine, without a driver).
	ErrorCardNotOwned = "CARD_NOT_OWNED"
	// ErrorCardChecksUnsupported answers a request about a card's checks to a
	// node whose agent predates them.
	ErrorCardChecksUnsupported                  = messages.ErrorCardChecksUnsupported
	ErrorNodeAcceleratorHasInstances            = "NODE_ACCELERATOR_HAS_INSTANCES"
	ErrorNodeDeleteHasInstances                 = messages.ErrorNodeDeleteHasInstances
	ErrorNodeInUse                              = messages.ErrorNodeInUse
	ErrorNodeDeleteCacheBusy                    = messages.ErrorNodeDeleteCacheBusy
	ErrorNodeDeleteSSHRequired                  = messages.ErrorNodeDeleteSSHRequired
	ErrorNodeUninstallUnconfirmed               = messages.ErrorNodeUninstallUnconfirmed
	ErrorNodeDeleteCleanupFailed                = messages.ErrorNodeDeleteCleanupFailed
	ErrorAuthNotConfigured                      = "AUTH_NOT_CONFIGURED"
	ErrorInvalidCredentials                     = "INVALID_CREDENTIALS"
	ErrorLoginThrottled                         = "LOGIN_THROTTLED"
	ErrorPasswordLength                         = "PASSWORD_LENGTH"
	ErrorPasswordCharacters                     = "PASSWORD_CHARACTERS"
	ErrorPasswordGuessable                      = "PASSWORD_GUESSABLE"
	ErrorPasswordUnchanged                      = "PASSWORD_UNCHANGED"
	ErrorCurrentPasswordInvalid                 = "CURRENT_PASSWORD_INVALID"
	ErrorAuthenticationRequired                 = messages.ErrorAuthenticationRequired
	ErrorManagementOriginRejected               = "MANAGEMENT_ORIGIN_REJECTED"
	ErrorAdministratorRequired                  = "ADMINISTRATOR_REQUIRED"
	ErrorUserNotFound                           = "USER_NOT_FOUND"
	ErrorTenantNotFound                         = messages.ErrorTenantNotFound
	ErrorUserDisabled                           = messages.ErrorUserDisabled
	ErrorAccountLocked                          = messages.ErrorAccountLocked
	ErrorLocalPasswordDisabled                  = "LOCAL_PASSWORD_DISABLED"
	ErrorLastLocalAdmin                         = "LAST_LOCAL_ADMIN"
	ErrorExternalIdentityInvalid                = messages.ErrorExternalIdentityInvalid
	ErrorExternalIdentityTaken                  = messages.ErrorExternalIdentityTaken
	ErrorExternalIdentityNotFound               = messages.ErrorExternalIdentityNotFound
	ErrorHostAddressRequired                    = "HOST_ADDRESS_REQUIRED"
	ErrorHostAddressInvalid                     = "HOST_ADDRESS_INVALID"
	ErrorServerDialAddressNotApplicable         = "SERVER_DIAL_ADDRESS_NOT_APPLICABLE"
	ErrorServerOutboundPolicyInvalid            = "SERVER_OUTBOUND_POLICY_INVALID"
	ErrorServerOutboundPolicyConflict           = "SERVER_OUTBOUND_POLICY_CONFLICT"
	ErrorServerOutboundPolicyReadOnly           = "SERVER_OUTBOUND_POLICY_READ_ONLY"
	ErrorServerOutboundPolicyUnavailable        = "SERVER_OUTBOUND_POLICY_UNAVAILABLE"
	ErrorServerListenInvalid                    = "SERVER_LISTEN_INVALID"
	ErrorServerListenNotLocal                   = "SERVER_LISTEN_NOT_LOCAL"
	ErrorServerListenLockout                    = "SERVER_LISTEN_LOCKOUT"
	ErrorServerListenReadOnly                   = "SERVER_LISTEN_READ_ONLY"
	ErrorServerRestartManual                    = "SERVER_RESTART_MANUAL"
	ErrorNodePrecheckUnavailable                = "NODE_PRECHECK_UNAVAILABLE"
	ErrorNodeInstallerUnavailable               = "NODE_INSTALLER_UNAVAILABLE"
	ErrorNodeInstallHostAlreadyNode             = "NODE_INSTALL_HOST_ALREADY_NODE"
	ErrorNodeInstallExistingAgent               = "NODE_INSTALL_EXISTING_AGENT"
	ErrorNodeInstallExistingAgentUnknown        = "NODE_INSTALL_EXISTING_AGENT_UNKNOWN"
	ErrorNodeInstallExistingAgentSelf           = "NODE_INSTALL_EXISTING_AGENT_SELF"
	ErrorNodeInstallExistingAgentSameDir        = "NODE_INSTALL_EXISTING_AGENT_SAME_DIR"
	ErrorNodeInstallDirUntraversable            = messages.ErrorNodeInstallDirUntraversable
	ErrorNodeStoreUnavailable                   = "NODE_STORE_UNAVAILABLE"
	ErrorNodeConnectionDiagnosticsInput         = "NODE_CONNECTION_DIAGNOSTICS_INPUT"
	ErrorNodeConnectionSettingsUnavailable      = "NODE_CONNECTION_SETTINGS_UNAVAILABLE"
	ErrorNodeRecoveryUnavailable                = "NODE_RECOVERY_UNAVAILABLE"
	ErrorPlatformSSHKeyMissing                  = "PLATFORM_SSH_KEY_MISSING"
	ErrorAIEndpointNotConfigured                = "AI_ENDPOINT_NOT_CONFIGURED"
	ErrorAITaskInvalid                          = "AI_TASK_INVALID"
	ErrorAITargetRequired                       = "AI_TARGET_REQUIRED"
	ErrorAIAskBusy                              = "AI_ASK_BUSY"
	ErrorAIImageInputOff                        = "AI_IMAGE_INPUT_OFF"
	ErrorAIImageInvalid                         = "AI_IMAGE_INVALID"
	ErrorAIImageRejected                        = "AI_IMAGE_REJECTED"
	ErrorAIUpstreamStalled                      = "AI_UPSTREAM_STALLED"
	ErrorAIPermissionModeInvalid                = "AI_PERMISSION_MODE_INVALID"
	ErrorAIConfirmActionsInvalid                = "AI_CONFIRM_ACTIONS_INVALID"
	ErrorPlatformTokenReadOnly                  = "PLATFORM_TOKEN_READ_ONLY"
	ErrorPlatformTokenRecoverableOnly           = "PLATFORM_TOKEN_RECOVERABLE_ONLY"
	ErrorPlatformTokenNotAllowed                = "PLATFORM_TOKEN_NOT_ALLOWED"
	ErrorPlatformTokenScopeInvalid              = "PLATFORM_TOKEN_SCOPE_INVALID"
	ErrorPlatformTokenNameInvalid               = "PLATFORM_TOKEN_NAME_INVALID"
	ErrorAPIKeyNameRequired                     = "API_KEY_NAME_REQUIRED"
	ErrorAPIKeyScopeInvalid                     = "API_KEY_SCOPE_INVALID"
	ErrorAPIKeyDeploymentUnknown                = "API_KEY_DEPLOYMENT_UNKNOWN"
	ErrorAPIKeyNotFound                         = "API_KEY_NOT_FOUND"
	ErrorPlatformTokenExpiryInvalid             = "PLATFORM_TOKEN_EXPIRY_INVALID"
	ErrorPlatformTokenIDInvalid                 = "PLATFORM_TOKEN_ID_INVALID"
	ErrorMCPDisabled                            = "MCP_DISABLED"
	ErrorAssistantLaunchSecretsRefused          = "ASSISTANT_LAUNCH_SECRETS_REFUSED" // the assistant or an MCP tool asked for environment values
	ErrorMetricRequired                         = "METRIC_REQUIRED"
	ErrorMetricUnknown                          = "METRIC_UNKNOWN"
	ErrorLogsFilterInvalid                      = "LOGS_FILTER_INVALID"
	ErrorQueryWindowInvalid                     = "QUERY_WINDOW_INVALID"
	ErrorLogsContextInvalid                     = "LOGS_CONTEXT_INVALID"
	ErrorLogsCursorInvalid                      = "LOGS_CURSOR_INVALID"
	ErrorLogsFilterInstancesConflict            = "LOGS_FILTER_INSTANCES_CONFLICT"
	ErrorLogsFilterInstancesTooMany             = "LOGS_FILTER_INSTANCES_TOO_MANY"
	ErrorTerminalTargetUnsupported              = "TERMINAL_TARGET_UNSUPPORTED"
	ErrorProviderActionInvalid                  = "PROVIDER_ACTION_INVALID"
	ErrorDigestImageUnsupported                 = "DIGEST_IMAGE_UNSUPPORTED"
	ErrorDeploymentNotActive                    = messages.ErrorDeploymentNotActive
	ErrorDeploymentDeleting                     = messages.ErrorDeploymentDeleting
	ErrorServedNameInUse                        = messages.ErrorServedNameInUse
	ErrorRestartStrategyInvalid                 = messages.ErrorRestartStrategyInvalid
	ErrorReplicasTooFew                         = messages.ErrorReplicasTooFew
	ErrorReplicasBodyShape                      = messages.ErrorReplicasBodyShape
	ErrorReplicasRemoveInvalid                  = messages.ErrorReplicasRemoveInvalid
	ErrorReplicasChanged                        = messages.ErrorReplicasChanged
	ErrorReplicasRemoveTooMany                  = messages.ErrorReplicasRemoveTooMany
	ErrorUnitUnknown                            = "UNIT_UNKNOWN"
	ErrorUnitNotFailed                          = "UNIT_NOT_FAILED"
	ErrorUnitRetryNotActive                     = "UNIT_RETRY_NOT_ACTIVE"
	ErrorReplicasNegative                       = messages.ErrorReplicasNegative
	ErrorRoutingPolicyInvalid                   = messages.ErrorRoutingPolicyInvalid
	ErrorDistributedReplicaCount                = messages.ErrorDistributedReplicaCount
	ErrorSleepNotEnabled                        = messages.ErrorSleepNotEnabled
	ErrorSleepEngineUnsupported                 = messages.ErrorSleepEngineUnsupported
	ErrorSleepInvalidLevel                      = "SLEEP_INVALID_LEVEL"
	ErrorSleepInvalidMode                       = "SLEEP_INVALID_MODE"
	ErrorSleepInvalidWakeOnRequest              = "SLEEP_INVALID_WAKE_ON_REQUEST"
	ErrorWakeInsufficientGPUMemory              = messages.ErrorWakeInsufficientGPUMemory
	ErrorWakeGPUHeldOutside                     = messages.ErrorWakeGPUHeldOutside
	ErrorSleepHostMemoryInsufficient            = messages.ErrorSleepHostMemoryInsufficient
	ErrorSleepHostBackingInsufficient           = messages.ErrorSleepHostBackingInsufficient
	ErrorNodeReplacementInvalid                 = messages.ErrorNodeReplacementInvalid
	ErrorReplicasPlaceOnTooMany                 = messages.ErrorReplicasPlaceOnTooMany
	ErrorReplicasPlaceOnRefused                 = messages.ErrorReplicasPlaceOnRefused
	ErrorDistributedNodeCount                   = messages.ErrorDistributedNodeCount
	ErrorDistributedTPRequired                  = messages.ErrorDistributedTPRequired
	ErrorMasterPortInvalid                      = messages.ErrorMasterPortInvalid
	ErrorDistributedDuplicateNode               = messages.ErrorDistributedDuplicateNode
	ErrorDistributedNodeOffline                 = messages.ErrorDistributedNodeOffline
	ErrorDistributedVendorMismatch              = messages.ErrorDistributedVendorMismatch
	ErrorDistributedGPUCount                    = messages.ErrorDistributedGPUCount
	ErrorDistributedParallelIndivisible         = messages.ErrorDistributedParallelIndivisible
	ErrorDistributedPartitionBackendUnavailable = messages.ErrorDistributedPartitionBackendUnavailable
	ErrorModelSourceIDRequired                  = messages.ErrorModelSourceIDRequired
	ErrorQuickRegisterFieldsRequired            = messages.ErrorQuickRegisterFieldsRequired
	ErrorQuickRegisterSourceUnsupported         = messages.ErrorQuickRegisterSourceUnsupported
	ErrorModelIDInvalid                         = "MODEL_ID_INVALID"
	ErrorDeploymentIDInvalid                    = "DEPLOYMENT_ID_INVALID"
	ErrorEventCursorInvalid                     = "EVENT_CURSOR_INVALID"
	ErrorEventLimitInvalid                      = "EVENT_LIMIT_INVALID"
	ErrorListPageInvalid                        = "LIST_PAGE_INVALID"
	ErrorListFilterInvalid                      = "LIST_FILTER_INVALID"
	ErrorModelInUse                             = messages.ErrorModelInUse
	ErrorModelAlreadyRegistered                 = messages.ErrorModelAlreadyRegistered
	ErrorModelInferenceConfigInvalid            = "MODEL_INFERENCE_CONFIG_INVALID"
	ErrorModelSourceIDInvalid                   = messages.ErrorModelSourceIDInvalid
	ErrorModelSourceIDFixed                     = messages.ErrorModelSourceIDFixed
	ErrorModelSourceIDTaken                     = messages.ErrorModelSourceIDTaken
	ErrorModelTransferActive                    = messages.ErrorModelTransferActive
	ErrorTemplateWeightModelsQueryInvalid       = "TEMPLATE_WEIGHT_MODELS_QUERY_INVALID"
	ErrorLocalModelPublicDownload               = "LOCAL_MODEL_PUBLIC_DOWNLOAD"
	ErrorPeerSyncActive                         = "PEER_SYNC_ACTIVE"
	ErrorModelSyncUnavailable                   = "MODEL_SYNC_UNAVAILABLE"
	ErrorAcquisitionCandidateStale              = messages.ErrorAcquisitionCandidateStale
	ErrorAcquisitionImageRequired               = messages.ErrorAcquisitionImageRequired
	ErrorSettingRemoved                         = "SETTING_REMOVED"
	ErrorPullSettingInvalid                     = "PULL_SETTING_INVALID"
	// ErrorCredentialLoginRejected: {host} refused the stored login.
	ErrorCredentialLoginRejected = "CREDENTIAL_LOGIN_REJECTED"
	// ErrorCredentialLoginFailed: the management node could not try the
	// login at {host} ({detail}).
	ErrorCredentialLoginFailed = "CREDENTIAL_LOGIN_FAILED"
	// ErrorSourceProbeFailed: the node could not run a connectivity test
	// ({detail}); an agent older than the server cannot.
	ErrorSourceProbeFailed     = "SOURCE_PROBE_FAILED"
	ErrorRuntimeRestartFailed  = "RUNTIME_RESTART_FAILED"
	ErrorImageSourceRemoved    = "IMAGE_SOURCE_REMOVED"
	ErrorImageSourceForbidden  = messages.ErrorImageSourceForbidden
	ErrorWeightsFetchForbidden = messages.ErrorWeightsFetchForbidden
	// ErrorSettingHasOwnRoute refuses the generic settings route for a
	// setting with a route of its own.
	ErrorSettingHasOwnRoute          = "SETTING_HAS_OWN_ROUTE"
	ErrorSecuritySettingsUnavailable = "SECURITY_SETTINGS_UNAVAILABLE"
	// ErrorBrandingUnavailable is GET /branding when the stored branding
	// cannot be read; the route is open, so the answer carries no cause.
	ErrorBrandingUnavailable = "BRANDING_UNAVAILABLE"
	// Telemetry export setting (telemetry_export.go).
	ErrorTelemetryEndpointInvalid         = "TELEMETRY_ENDPOINT_INVALID"
	ErrorTelemetryHeaderInvalid           = "TELEMETRY_HEADER_INVALID"
	ErrorTelemetryHeaderValueRequired     = "TELEMETRY_HEADER_VALUE_REQUIRED"
	ErrorTelemetrySampleRatioInvalid      = "TELEMETRY_SAMPLE_RATIO_INVALID"
	ErrorTelemetryTraceLinkInvalid        = "TELEMETRY_TRACE_LINK_INVALID"
	ErrorNetworkNotFound                  = messages.ErrorNetworkNotFound
	ErrorNetworkDedicatedUnavailable      = "NETWORK_DEDICATED_UNAVAILABLE"
	ErrorNetworkNameRequired              = "NETWORK_NAME_REQUIRED"
	ErrorNetworkNameTaken                 = "NETWORK_NAME_TAKEN"
	ErrorNetworkRoleInvalid               = "NETWORK_ROLE_INVALID"
	ErrorNetworkTypeInvalid               = "NETWORK_TYPE_INVALID"
	ErrorNetworkTypeRoleInvalid           = "NETWORK_TYPE_ROLE_INVALID"
	ErrorNetworkSelectorInvalid           = "NETWORK_SELECTOR_INVALID"
	ErrorNetworkAttachmentTargetInvalid   = "NETWORK_ATTACHMENT_TARGET_INVALID"
	ErrorNetworkAttachmentExists          = "NETWORK_ATTACHMENT_EXISTS"
	ErrorNetworkAttachmentNotFound        = "NETWORK_ATTACHMENT_NOT_FOUND"
	ErrorNetworkOverrideInvalid           = "NETWORK_OVERRIDE_INVALID"
	ErrorNetworkHCALast                   = "NETWORK_HCA_LAST"
	ErrorNetworkHCANotRDMA                = "NETWORK_HCA_NOT_RDMA"
	ErrorNetworkHCANodeInvalid            = "NETWORK_HCA_NODE_INVALID"
	ErrorNetworkHCAInvalid                = "NETWORK_HCA_INVALID"
	ErrorBenchmarkServerOriginUnavailable = messages.ErrorBenchmarkServerOriginUnavailable
	ErrorServerURLRequired                = messages.ErrorServerURLRequired
	ErrorServerURLInvalid                 = messages.ErrorServerURLInvalid
	ErrorServerURLNotApplicable           = "SERVER_URL_NOT_APPLICABLE"
	ErrorServerDialListenInvalid          = messages.ErrorServerDialListenInvalid
	ErrorInstallDirInvalid                = messages.ErrorInstallDirInvalid
	ErrorInstanceRestartRequired          = "INSTANCE_RESTART_REQUIRED"
	ErrorManagementRolesNodesRequired     = "MANAGEMENT_ROLES_NODES_REQUIRED"
	ErrorManagementRolesConflict          = "MANAGEMENT_ROLES_CONFLICT"
	ErrorManagementRolesNodeNotFound      = "MANAGEMENT_ROLES_NODE_NOT_FOUND"
	ErrorComputeNetworkNone               = messages.ErrorComputeNetworkNone
	ErrorComputeNetworkMixed              = messages.ErrorComputeNetworkMixed
	ErrorComputeNetworkMismatch           = messages.ErrorComputeNetworkMismatch
	ErrorNetworkTestUnsupported           = messages.ErrorNetworkTestUnsupported
	ErrorNetworkTestNodeCount             = messages.ErrorNetworkTestNodeCount
	ErrorNetworkTestNodeInvalid           = messages.ErrorNetworkTestNodeInvalid
	ErrorNetworkTestScopeInvalid          = messages.ErrorNetworkTestScopeInvalid
	ErrorNetworkTestRunning               = messages.ErrorNetworkTestRunning
	ErrorNetworkTestKindInvalid           = messages.ErrorNetworkTestKindInvalid
	ErrorNetworkTestPatternInvalid        = messages.ErrorNetworkTestPatternInvalid
	ErrorNetworkTestTooLong               = messages.ErrorNetworkTestTooLong
	ErrorNetworkTestNoProbes              = messages.ErrorNetworkTestNoProbes
	ErrorLocalStorageDisabled             = "LOCAL_STORAGE_DISABLED"
	ErrorLocalModelFieldsRequired         = "LOCAL_MODEL_FIELDS_REQUIRED"
	ErrorModelPathRequired                = "MODEL_PATH_REQUIRED"
	ErrorModelFilePathOccupied            = messages.ErrorModelFilePathOccupied
	ErrorLocalModelMetadataRefresh        = messages.ErrorLocalModelMetadataRefresh
	ErrorModelMetadataUnavailable         = messages.ErrorModelMetadataUnavailable
	// Why a model's source gave no metadata (deployment.ModelSourceNotice).
	ErrorModelMetadataUnreachable          = messages.ErrorModelMetadataUnreachable
	ErrorModelMetadataForbidden            = messages.ErrorModelMetadataForbidden
	ErrorModelSourceUnavailable            = messages.ErrorModelSourceUnavailable
	ErrorPreflightMinimumNodes             = messages.ErrorPreflightMinimumNodes
	ErrorPreflightMaximumNodes             = messages.ErrorPreflightMaximumNodes
	ErrorPreflightNodeRequired             = messages.ErrorPreflightNodeRequired
	ErrorPreflightNodeWhitespace           = messages.ErrorPreflightNodeWhitespace
	ErrorPreflightDuplicateNode            = messages.ErrorPreflightDuplicateNode
	ErrorPreflightPortInvalid              = messages.ErrorPreflightPortInvalid
	ErrorPreflightDurationInvalid          = messages.ErrorPreflightDurationInvalid
	ErrorPreflightNodeInvalid              = messages.ErrorPreflightNodeInvalid
	ErrorPreflightNodeOffline              = messages.ErrorPreflightNodeOffline
	ErrorPreflightNodesNotVisible          = messages.ErrorPreflightNodesNotVisible
	ErrorServerUpgradeUnavailable          = "SERVER_UPGRADE_UNAVAILABLE"
	ErrorServerUpgradeArchiveInvalid       = "SERVER_UPGRADE_ARCHIVE_INVALID"
	ErrorServerAlreadyAtRelease            = "SERVER_ALREADY_AT_RELEASE"
	ErrorServerNewerThanRelease            = "SERVER_NEWER_THAN_RELEASE"
	ErrorUpdateChannelReadOnly             = "UPDATE_CHANNEL_READ_ONLY"
	ErrorUpdateAutoCheckReadOnly           = "UPDATE_AUTO_CHECK_READ_ONLY"
	ErrorUpdateAutoCheckInvalid            = "UPDATE_AUTO_CHECK_INVALID"
	ErrorUpgradeInProgress                 = "SERVER_UPGRADE_IN_PROGRESS"
	ErrorUpgradeSelectionChanged           = "SERVER_UPGRADE_SELECTION_CHANGED"
	ErrorUpgradeAttemptFinished            = "SERVER_UPGRADE_ATTEMPT_FINISHED"
	ErrorUpgradeBackupRequired             = "SERVER_UPGRADE_BACKUP_REQUIRED"
	ErrorUpgradeSelectionInvalid           = "SERVER_UPGRADE_SELECTION_INVALID"
	ErrorUpgradeWithdrawn                  = "SERVER_UPGRADE_WITHDRAWN"
	ErrorUpdateChannelInvalid              = "UPDATE_CHANNEL_INVALID"
	ErrorUsageReportReadOnly               = "USAGE_REPORT_READ_ONLY"
	ErrorUsageReportInvalid                = "USAGE_REPORT_INVALID"
	ErrorUsageReportUnavailable            = "USAGE_REPORT_UNAVAILABLE"
	ErrorExperienceUnavailable             = "EXPERIENCE_UNAVAILABLE"
	ErrorExperienceInvalid                 = "EXPERIENCE_INVALID"
	ErrorExperienceFailed                  = "EXPERIENCE_FAILED"
	ErrorNoticeIDsInvalid                  = "NOTICE_IDS_INVALID"
	ErrorImageRefRequired                  = "IMAGE_REF_REQUIRED"
	ErrorImageTagRequired                  = "IMAGE_TAG_REQUIRED"
	ErrorImagePurposeInvalid               = "IMAGE_PURPOSE_INVALID"
	ErrorImageEngineRequired               = "IMAGE_ENGINE_REQUIRED"
	ErrorStorageEnabledRequired            = "STORAGE_ENABLED_REQUIRED"
	ErrorStorageConfigChanged              = "STORAGE_CONFIG_CHANGED"
	ErrorStorageInUse                      = messages.ErrorStorageInUse
	ErrorStorageIsDefault                  = messages.ErrorStorageIsDefault
	ErrorStorageExportTaken                = messages.ErrorStorageExportTaken
	ErrorStorageNameTaken                  = messages.ErrorStorageNameTaken
	ErrorStorageDisabled                   = messages.ErrorStorageDisabled
	ErrorStorageNotWritable                = messages.ErrorStorageNotWritable
	ErrorStorageTargetsRequired            = messages.ErrorStorageTargetsRequired
	ErrorStorageNameInvalid                = messages.ErrorStorageNameInvalid
	ErrorStorageExportInvalid              = messages.ErrorStorageExportInvalid
	ErrorStorageOptionsInvalid             = messages.ErrorStorageOptionsInvalid
	ErrorStorageTypeInvalid                = messages.ErrorStorageTypeInvalid
	ErrorStoragePathInvalid                = messages.ErrorStoragePathInvalid
	ErrorStoragePathDenied                 = messages.ErrorStoragePathDenied
	ErrorStoragePathRequired               = messages.ErrorStoragePathRequired
	ErrorStorageCacheLimitNegative         = messages.ErrorStorageCacheLimitNegative
	ErrorStorageImportCountInvalid         = "STORAGE_IMPORT_COUNT_INVALID"
	ErrorStorageProbeFailed                = messages.ErrorStorageProbeFailed
	ErrorStorageUnavailableOnNode          = messages.ErrorStorageUnavailableOnNode
	ErrorStorageScanFailed                 = "STORAGE_SCAN_FAILED"
	ErrorModelMissingInStorage             = "MODEL_MISSING_IN_STORAGE"
	ErrorStorageSharedByOtherControlPlanes = "STORAGE_SHARED_BY_OTHER_CONTROL_PLANES"
	ErrorBenchmarkGPUCountNegative         = "BENCHMARK_GPU_COUNT_NEGATIVE"
	ErrorBenchmarkDetailCapTooLarge        = "BENCHMARK_DETAIL_CAP_TOO_LARGE"
	ErrorBenchmarkTargetInactive           = messages.ErrorBenchmarkTargetInactive
	ErrorBenchmarkChatRequired             = messages.ErrorBenchmarkChatRequired
	ErrorBenchmarkLeaderNotRunning         = messages.ErrorBenchmarkLeaderNotRunning
	ErrorBenchmarkInstanceOrigin           = messages.ErrorBenchmarkInstanceOrigin
	ErrorBenchmarkNodeOriginNotAllowed     = messages.ErrorBenchmarkNodeOriginNotAllowed
	ErrorBenchmarkPriorityClassGateway     = messages.ErrorBenchmarkPriorityClassGateway
	ErrorBenchmarkExternalURLRequired      = "BENCHMARK_EXTERNAL_URL_REQUIRED"
	ErrorBenchmarkServerActive             = "BENCHMARK_SERVER_ACTIVE"
	ErrorBenchmarkRunConflict              = "BENCHMARK_RUN_CONFLICT"
	ErrorBenchmarkConflictPolicyAmbiguous  = messages.ErrorBenchmarkConflictPolicyAmbiguous
	ErrorBenchmarkAgentRPCUnavailable      = "BENCHMARK_AGENT_RPC_UNAVAILABLE"
	ErrorBenchmarkCancelUnconfirmed        = messages.ErrorBenchmarkCancelUnconfirmed
	ErrorBenchmarkURLRequired              = "BENCHMARK_URL_REQUIRED"
	ErrorBenchmarkModelsEmpty              = "BENCHMARK_MODELS_EMPTY"
	ErrorBenchmarkDatasetEmpty             = "BENCHMARK_DATASET_EMPTY"
	// ErrorBenchmarkDatasetTooLarge: the imported dataset, answered as the
	// create carries it, is {bytes} bytes, over the {limit} a create takes;
	// {samples} is how many samples it holds.
	ErrorBenchmarkDatasetTooLarge               = "BENCHMARK_DATASET_TOO_LARGE"
	ErrorBenchmarkArtifactDirUnavailable        = "BENCHMARK_ARTIFACT_DIR_UNAVAILABLE"
	ErrorBenchmarkTokenizerEmpty                = "BENCHMARK_TOKENIZER_EMPTY"
	ErrorBenchmarkTokenizerUnsupported          = "BENCHMARK_TOKENIZER_UNSUPPORTED"
	ErrorBenchmarkTokenizerSourceInvalid        = "BENCHMARK_TOKENIZER_SOURCE_INVALID"
	ErrorBenchmarkTokenizerNotManaged           = "BENCHMARK_TOKENIZER_NOT_MANAGED" // {tokenizer_ref}: a file the run cannot read from where its load comes
	ErrorBenchmarkTokenizerNotOnNode            = "BENCHMARK_TOKENIZER_NOT_ON_NODE" // {tokenizer_ref}: a tokenizer the server keeps, for a load a node sends
	ErrorBenchmarkTargetSnapshotFailed          = "BENCHMARK_TARGET_SNAPSHOT_FAILED"
	ErrorBenchmarkDatasetRetired                = "BENCHMARK_DATASET_RETIRED"
	ErrorBenchmarkAgenticInvalid                = messages.ErrorBenchmarkAgenticInvalid
	ErrorBenchmarkAgenticTokenizer              = "BENCHMARK_AGENTIC_TOKENIZER_REQUIRED"
	ErrorBenchmarkParameterInvalid              = messages.ErrorBenchmarkParameterInvalid
	ErrorBenchmarkLoadValueInvalid              = messages.ErrorBenchmarkLoadValueInvalid
	ErrorBenchmarkOpenLoopMode                  = messages.ErrorBenchmarkOpenLoopMode
	ErrorBenchmarkLoadFieldNotApplicable        = messages.ErrorBenchmarkLoadFieldNotApplicable
	ErrorBenchmarkAgentArrivalUnsupported       = messages.ErrorBenchmarkAgentArrivalUnsupported
	ErrorBenchmarkAgentInteractivityUnsupported = messages.ErrorBenchmarkAgentInteractivityUnsupported
	ErrorBenchmarkAgentEvidenceUnsupported      = messages.ErrorBenchmarkAgentEvidenceUnsupported
	ErrorSettingJSONInvalid                     = messages.ErrorSettingJSONInvalid
	ErrorCommunityCatalogSchemaInvalid          = "COMMUNITY_CATALOG_SCHEMA_INVALID"
	ErrorNetworkRewriteInvalid                  = "NETWORK_REWRITE_INVALID"
	ErrorDeploymentNodeInvalid                  = messages.ErrorDeploymentNodeInvalid
	ErrorAutomaticPlacementUnavailable          = messages.ErrorAutomaticPlacementUnavailable
	ErrorAutomaticPlacementStale                = messages.ErrorAutomaticPlacementStale
	ErrorTargetVendorInvalid                    = messages.ErrorTargetVendorInvalid
	ErrorBenchmarkProbeFailed                   = "BENCHMARK_PROBE_FAILED"
	ErrorBenchmarkEndpointNotFound              = "BENCHMARK_ENDPOINT_NOT_FOUND"
	ErrorHTTPDirectoryUnreachable               = messages.ErrorHTTPDirectoryUnreachable
	ErrorHTTPDirectoryNotAModel                 = messages.ErrorHTTPDirectoryNotAModel
	ErrorHTTPDirectoryTooLarge                  = messages.ErrorHTTPDirectoryTooLarge
	ErrorModelSourceRequiresNewerAgent          = messages.ErrorModelSourceRequiresNewerAgent
	ErrorModelSourceURLRequired                 = messages.ErrorModelSourceURLRequired
	ErrorModelSourceURLInvalid                  = messages.ErrorModelSourceURLInvalid
	ErrorImageArchiveURLRequired                = "IMAGE_ARCHIVE_URL_REQUIRED"
	ErrorImageArchiveURLInvalid                 = "IMAGE_ARCHIVE_URL_INVALID"
	ErrorImageArchiveURLUnreachable             = "IMAGE_ARCHIVE_URL_UNREACHABLE"
	ErrorImageArchiveURLUpstreamStatus          = "IMAGE_ARCHIVE_URL_UPSTREAM_STATUS"
	ErrorImageArchiveURLPolicyDenied            = "IMAGE_ARCHIVE_URL_POLICY_DENIED"
	ErrorImageArchiveURLPolicyBlocked           = "IMAGE_ARCHIVE_URL_POLICY_BLOCKED"
	ErrorImageArchiveURLNotDeclared             = "IMAGE_ARCHIVE_URL_NOT_DECLARED"
	ErrorMonitorRangeInvalid                    = "MONITOR_RANGE_INVALID"
	ErrorMonitorMetricInvalid                   = "MONITOR_METRIC_INVALID"
	ErrorMonitorGroupInvalid                    = "MONITOR_GROUP_INVALID"
	ErrorMonitorAggregationInvalid              = "MONITOR_AGGREGATION_INVALID"
	ErrorMonitorSeriesTooLarge                  = "MONITOR_SERIES_TOO_LARGE"
	ErrorMonitorRequestsViewInvalid             = "MONITOR_REQUESTS_VIEW_INVALID"
	ErrorMonitorRequestsQueryInvalid            = "MONITOR_REQUESTS_QUERY_INVALID"
	// ErrorMonitorDeploymentDeleted: the deployment ({deployment_id}) was
	// deleted; {name} and {served_name} are the names it left.
	ErrorMonitorDeploymentDeleted = "MONITOR_DEPLOYMENT_DELETED"
	// ErrorLaunchConfigConflict is produced by deploy.Materialize, not by this
	// package. It is spelled out here because this file is the inventory every
	// client and the locale check read to learn which codes the API can return,
	// and an alias would be invisible to both. The two constants are asserted
	// equal by TestLaunchConfigConflictCodeMatchesItsProducer.
	ErrorLaunchConfigConflict = "LAUNCH_CONFIG_CONFLICT"
	// ErrorLaunchConfigUnsetConflict is likewise produced by deploy.Materialize.
	ErrorLaunchConfigUnsetConflict = "LAUNCH_CONFIG_UNSET_CONFLICT"
	// ErrorLaunchConfigTemplateConflict is likewise produced by deploy.Materialize.
	ErrorLaunchConfigTemplateConflict = "LAUNCH_CONFIG_TEMPLATE_CONFLICT"
	// The docker argument codes are produced by deploy.ValidateDockerArgs
	// and spelled out here for the same inventory reason; the pairs are asserted
	// equal by TestDockerArgCodesMatchTheirProducer.
	ErrorDockerArgPlatformManaged    = "DOCKER_ARG_PLATFORM_MANAGED"
	ErrorDockerArgUseShmField        = "DOCKER_ARG_USE_SHM_FIELD"
	ErrorDockerArgUseEnvField        = "DOCKER_ARG_USE_ENV_FIELD"
	ErrorDockerArgUseMountField      = "DOCKER_ARG_USE_MOUNT_FIELD"
	ErrorDockerArgUseEntrypointField = "DOCKER_ARG_USE_ENTRYPOINT_FIELD"
	ErrorDockerArgUseResourceField   = "DOCKER_ARG_USE_RESOURCE_FIELD"
	ErrorDockerArgNotAnOption        = "DOCKER_ARG_NOT_AN_OPTION"
	ErrorDockerArgValueMissing       = "DOCKER_ARG_VALUE_MISSING"
	ErrorShmSizeWithHostIPC          = "SHM_SIZE_WITH_HOST_IPC"
	// The data-parallel codes are produced by each engine's topology
	// validation in deploy and spelled out here for the same inventory reason;
	// TestDataParallelCodesMatchTheirProducer asserts the pairs equal.
	ErrorDataParallelGPUCount         = "DATA_PARALLEL_GPU_COUNT"
	ErrorDataParallelAttentionDivisor = "DATA_PARALLEL_ATTENTION_DIVISOR"
	ErrorFieldInvalid                 = messages.ErrorFieldInvalid
	ErrorRequestFieldUnknown          = messages.ErrorRequestFieldUnknown
	ErrorRequestFieldType             = messages.ErrorRequestFieldType
	ErrorRequestFieldMisplaced        = messages.ErrorRequestFieldMisplaced
	ErrorRequestFieldDuplicate        = messages.ErrorRequestFieldDuplicate
	ErrorEngineInvalid                = messages.ErrorEngineInvalid
	ErrorExtraArgsInvalid             = messages.ErrorExtraArgsInvalid
	// ErrorExtraArgsJSONInvalid answers a JSON-valued engine flag typed into
	// extra_args with a value that is not JSON ({flag}, {value}); it is
	// produced by deploy.ValidateExtraArgsJSON.
	ErrorExtraArgsJSONInvalid = "EXTRA_ARGS_JSON_INVALID"
	// The Ascend sleep-mode codes are produced by deploy's vLLM launch
	// preparation and spelled out here for the same inventory reason;
	// TestAscendSleepCodesMatchTheirProducer asserts the pairs equal.
	ErrorAscendSleepAdditionalConfigInvalid = "ASCEND_SLEEP_ADDITIONAL_CONFIG_INVALID"
	ErrorAscendSleepWeightNZConflict        = "ASCEND_SLEEP_WEIGHT_NZ_CONFLICT"
	ErrorAscendSleepExpandableSegments      = "ASCEND_SLEEP_EXPANDABLE_SEGMENTS"
	ErrorMountContainerPath                 = messages.ErrorMountContainerPath
	ErrorMountHostPath                      = messages.ErrorMountHostPath
	ErrorMountTargetNested                  = messages.ErrorMountTargetNested
	// ErrorQuickParamJSON and ErrorQuickParamPath are likewise produced by
	// deploy's launch validation, on json- and path-typed parameters.
	ErrorAcceleratorFeatureUnsupported      = messages.ErrorAcceleratorFeatureUnsupported
	ErrorAcceleratorDeviceSelectionRequired = messages.ErrorAcceleratorDeviceSelectionRequired
	ErrorQuickParamJSON                     = "QUICK_PARAM_JSON_INVALID"
	ErrorQuickParamPath                     = "QUICK_PARAM_PATH_INVALID"
)

// ErrorAIDefaultRequired answers a patch that would clear the default mark on
// the only stored AI service. The console shows the switch on every row, and
// clearing the last mark would leave the assistant with services stored and none
// of them in use - a state the console cannot show and the operator cannot
// repair except by marking another row first.
const ErrorAIDefaultRequired = "AI_DEFAULT_REQUIRED"

// Automatic placement of multi-node and PD deployments (placement_mode
// "auto"; deployments_auto_units.go).
const (
	ErrorUnitPlacementNone        = messages.ErrorUnitPlacementNone
	ErrorAutoPlacementTPRequired  = messages.ErrorAutoPlacementTPRequired
	ErrorAutoPlacementPDMultiNode = messages.ErrorAutoPlacementPDMultiNode
	ErrorPlacementGPUNotOnNode    = messages.ErrorPlacementGPUNotOnNode
	// A request's placement numbers and the cards they must fit
	// (planning.RequestPlacementNumbers, planning.CheckPinnedParallelism).
	ErrorPlacementNumberInvalid         = messages.ErrorPlacementNumberInvalid
	ErrorPlacementGPUDuplicate          = messages.ErrorPlacementGPUDuplicate
	ErrorPlacementParallelCardsMismatch = messages.ErrorPlacementParallelCardsMismatch
	ErrorPlacementModeShape             = messages.ErrorPlacementModeShape
)

// Deployment edit codes (GET /deployments/{id}/draft, PUT /deployments/{id}).
const (
	// ErrorDeploymentFieldNotEditable: an edit changes a field an existing
	// deployment cannot change ({field}); cloning the deployment changes it.
	ErrorDeploymentFieldNotEditable = "DEPLOYMENT_FIELD_NOT_EDITABLE"
	// ErrorDeploymentChanged: the deployment's configuration changed since
	// the draft the edit was made on was read.
	ErrorDeploymentChanged          = "DEPLOYMENT_CHANGED"
	ErrorDeploymentEditApplyInvalid = messages.ErrorDeploymentEditApplyInvalid
)

// dGPU quota codes: why a deployment's dGPU quota could not be changed
// (PUT /deployments/{id}/dgpu).
const (
	ErrorDGPUQuotaInvalid        = messages.ErrorDGPUQuotaInvalid
	ErrorDGPUQuotaNotPartitioned = messages.ErrorDGPUQuotaNotPartitioned
	ErrorDGPUQuotaNotEditable    = messages.ErrorDGPUQuotaNotEditable
	ErrorDGPUQuotaNoRoom         = messages.ErrorDGPUQuotaNoRoom
	// ErrorDGPUQuotaAsleep: a replica is asleep or ordered to sleep; the
	// replacement would wake it, so it is woken first.
	ErrorDGPUQuotaAsleep = "DGPU_QUOTA_ASLEEP"
)

// Node requirement codes planning raises when it checks where a deployment
// may run.
const (
	ErrorNodeRequirementsInvalid     = messages.ErrorNodeRequirementsInvalid
	ErrorNodeRequirementsUnmet       = messages.ErrorNodeRequirementsUnmet
	ErrorPlacementStrategyInvalid    = messages.ErrorPlacementStrategyInvalid
	ErrorDeploymentNeverFits         = messages.ErrorDeploymentNeverFits
	ErrorDeploymentRankNeverFits     = messages.ErrorDeploymentRankNeverFits
	ErrorGPUUtilizationTooLow        = messages.ErrorGPUUtilizationTooLow
	ErrorNodeRequirementsNotEditable = messages.ErrorNodeRequirementsNotEditable
)

// Replica codes planning raises when it checks a deployment's replicas.
const (
	ErrorReplicasTooMany             = messages.ErrorReplicasTooMany
	ErrorReplicaUnitRanks            = messages.ErrorReplicaUnitRanks
	ErrorReplicaUnitNode             = messages.ErrorReplicaUnitNode
	ErrorReplicaUnitNodeOffline      = messages.ErrorReplicaUnitNodeOffline
	ErrorReplicaUnitGPUs             = messages.ErrorReplicaUnitGPUs
	ErrorReplicaUnitGPUsInsufficient = messages.ErrorReplicaUnitGPUsInsufficient
	ErrorReplicaUnitRequirements     = messages.ErrorReplicaUnitRequirements
	ErrorReplicaUnitVendorMismatch   = messages.ErrorReplicaUnitVendorMismatch
	ErrorReplicaLeaderShared         = messages.ErrorReplicaLeaderShared
	ErrorInstanceNotServing          = messages.ErrorInstanceNotServing
	ErrorSleepRoleCannotEmpty        = messages.ErrorSleepRoleCannotEmpty
)

// Storage files codes (ADR 0053; storage_files*.go): why browsing, a transfer
// or a change to a storage's files was refused.
const (
	ErrorStorageFilePathInvalid    = "STORAGE_FILE_PATH_INVALID"
	ErrorStorageFileNodeRequired   = "STORAGE_FILE_NODE_REQUIRED"
	ErrorStorageFileRegionReadonly = "STORAGE_FILE_REGION_READONLY"
	ErrorStorageFileNotFound       = "STORAGE_FILE_NOT_FOUND"
	ErrorStorageFileExists         = "STORAGE_FILE_EXISTS"
	// ErrorStorageFileAgentUnsupported: the agent on {node} predates storage
	// files.
	ErrorStorageFileAgentUnsupported = "STORAGE_FILE_AGENT_UNSUPPORTED"
	ErrorStorageFileExtractFailed    = "STORAGE_FILE_EXTRACT_FAILED"
	// ErrorStorageFileDataLaneUnavailable: {node} has no data lane attached
	// for a transfer now; retryable.
	ErrorStorageFileDataLaneUnavailable = "STORAGE_FILE_DATA_LANE_UNAVAILABLE"
	// ErrorStorageFileOperationFailed: the agent on {node} failed for a reason
	// without a code of its own, or the transfer broke.
	ErrorStorageFileOperationFailed = "STORAGE_FILE_OPERATION_FAILED"
)

// Cluster enrollment codes. English fallbacks stay at the call site.
const (
	ErrorClusterTLSRequired        = "CLUSTER_TLS_REQUIRED"
	ErrorClusterRequestInvalid     = "CLUSTER_REQUEST_INVALID"
	ErrorClusterUnavailable        = messages.ErrorClusterUnavailable
	ErrorClusterInvitationRequired = "CLUSTER_INVITATION_REQUIRED"
	ErrorClusterIdentityMismatch   = "CLUSTER_IDENTITY_MISMATCH"
	ErrorClusterAdmissionRejected  = "CLUSTER_ADMISSION_REJECTED"
	ErrorClusterUpgradeInProgress  = "CLUSTER_UPGRADE_IN_PROGRESS"  // every business answer of a member during a cluster schema upgrade
	ErrorClusterClockSkew          = messages.ErrorClusterClockSkew // readiness and business of a member whose clock is {offset_ms} off the leader's (beyond {limit_ms})
)

// ErrorServerSettingPerMember refuses, on a member of a control plane
// cluster, a console change to what each member keeps for itself: its
// listen addresses or its restart ({setting}: listen, restart). The change
// is made on the member's host, in its server.yaml ({config_path}), then the
// members are restarted one at a time (ADR 0120 decision 6.4).
const ErrorServerSettingPerMember = "SERVER_SETTING_PER_MEMBER"

// ErrorServerSettingReadOnly refuses a write to a server.yaml-backed setting
// on a single server started without server.yaml, where changes cannot persist.
const ErrorServerSettingReadOnly = "SERVER_SETTING_READ_ONLY"

// ErrorExperienceClusterMember refuses every experience environment route on
// a member of a control plane cluster ({reason}: cluster_member): its process
// and data would live on whichever member served the request and stay there
// when the leader moves (ADR 0120 decision 6.5).
const ErrorExperienceClusterMember = "EXPERIENCE_CLUSTER_MEMBER"

// ErrorServerStorageFull answers any request whose write failed because the
// server's disk is full (store.IsStorageFull), whichever handler it reached.
const ErrorServerStorageFull = "SERVER_STORAGE_FULL"

// ErrorLogStreamEnded: an instance's live log ended without the agent saying
// why (an agent older than proto.CapLogtailEnd, or the stream was cut); the
// console follows again.
const ErrorLogStreamEnded = "LOG_STREAM_ENDED"
