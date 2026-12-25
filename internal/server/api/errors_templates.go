package api

import "gpuworks.ai/gpuworks/internal/server/messages"

// Portable template exports and online catalog selections.
const (
	ErrorTemplateExportSelection = messages.ErrorTemplateExportSelection

	ErrorOnlineCatalogChanged    = "ONLINE_CATALOG_CHANGED"
	ErrorOnlineSelectionRequired = "ONLINE_TEMPLATE_SELECTION_REQUIRED"
	ErrorOnlineSpecUnavailable   = "ONLINE_TEMPLATE_UNAVAILABLE"
	ErrorOnlineSpecConflict      = messages.ErrorOnlineSpecConflict
)
