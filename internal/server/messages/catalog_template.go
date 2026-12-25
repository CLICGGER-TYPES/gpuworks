package messages

// Saving a deployment as an inference template
// (POST /api/v1/deployments/{id}/catalog-template, see
// docs/how-to/save-deployment-as-template.md).
const (
	// ErrorTemplateExportUnavailable reports a deployment that cannot be
	// saved as a template; params.reason says why.
	ErrorTemplateExportUnavailable = "TEMPLATE_EXPORT_UNAVAILABLE"
	// ErrorLaunchNotExportable reports a launch configuration whose command
	// line cannot be reproduced from catalog args ({engine}).
	ErrorLaunchNotExportable = "LAUNCH_NOT_EXPORTABLE"
)

// ErrorTemplateExportSelection: a template's export or clone takes one spec
// and its source together, and has to when a built-in and a user spec share a
// name.
const ErrorTemplateExportSelection = "TEMPLATE_EXPORT_SELECTION_REQUIRED"

// Refusals of importing into the template library.
const (
	// ErrorCatalogPackageRequiredForFiles: a YAML document names documentation
	// or assets, whose content only a package or the template it overwrites
	// has.
	ErrorCatalogPackageRequiredForFiles = "CATALOG_PACKAGE_REQUIRED_FOR_FILES"
	// ErrorOfficialCatalogPackageRequired: an official catalog is not a package
	// archive.
	ErrorOfficialCatalogPackageRequired = "OFFICIAL_CATALOG_PACKAGE_REQUIRED"
	// ErrorOnlineSpecConflict: a user spec has the name of the spec chosen from
	// a channel, and overwriting it was not asked for.
	ErrorOnlineSpecConflict = "ONLINE_TEMPLATE_CONFLICT"
	// ErrorOnlineModelIDTaken: a template that is not in the shared library has
	// the model ID of the spec chosen from a channel; overwriting cannot help.
	ErrorOnlineModelIDTaken = "ONLINE_TEMPLATE_MODEL_ID_TAKEN"
)

// Operation checks of a template export (ADR 0067). Each names the operation
// ({operation}) and, when the request was answered, {http_status}; the
// gateway's own error text travels as the check's evidence.
const (
	// CheckTemplateOperationAnswered: the operation answered with a 2xx.
	CheckTemplateOperationAnswered = "TEMPLATE_OPERATION_ANSWERED"
	// CheckTemplateOperationHTTPError: the operation answered with a status
	// other than 2xx.
	CheckTemplateOperationHTTPError = "TEMPLATE_OPERATION_HTTP_ERROR"
	// CheckTemplateOperationNoReplica: no running replica took the request.
	CheckTemplateOperationNoReplica = "TEMPLATE_OPERATION_NO_REPLICA"
	// CheckTemplateOperationTimedOut: the request did not finish within the
	// export's bound (or the export was cancelled).
	CheckTemplateOperationTimedOut = "TEMPLATE_OPERATION_TIMED_OUT"
	// CheckTemplateOperationReplyIncomplete: the request failed, or a 2xx
	// reply broke off after its headers, so its status proves nothing.
	CheckTemplateOperationReplyIncomplete = "TEMPLATE_OPERATION_REPLY_INCOMPLETE"
	// CheckTemplateOperationNotProbed (skip): no test request is sent for this
	// operation, because one is slow or costly (video, image, speech).
	CheckTemplateOperationNotProbed = "TEMPLATE_OPERATION_NOT_PROBED"
	// CheckTemplateOperationNoEndpoint (skip): the operation declares no
	// endpoint a request could be sent to.
	CheckTemplateOperationNoEndpoint = "TEMPLATE_OPERATION_NO_ENDPOINT"
)

// Field validation codes returned by GET /api/v1/inference-templates/chips/resolve
// (ADR 0067). Each code is rendered by the console under
// inferenceTemplates:chips.errors.<CODE>.
const (
	ChipFieldErrorNameRequired   = "NAME_REQUIRED"
	ChipFieldErrorNameTooLong    = "NAME_TOO_LONG"
	ChipFieldErrorVendorInvalid  = "VENDOR_INVALID"
	ChipFieldErrorCCRequired     = "CC_REQUIRED"
	ChipFieldErrorCCInvalid      = "CC_INVALID"
	ChipFieldErrorArchIDRequired = "ARCH_ID_REQUIRED"
	ChipFieldErrorArchIDInvalid  = "ARCH_ID_INVALID"
)
