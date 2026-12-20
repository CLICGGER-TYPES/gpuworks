package dto

import "gpuworks.ai/gpuworks/internal/server/messages"

// CatalogTemplateExportRequest is POST /api/v1/deployments/{id}/catalog-template.
// IncludeEnv names the deployment's own env keys to keep in the spec; every
// other one is left out, because the export is a file meant to be shared.
type CatalogTemplateExportRequest struct {
	IncludeEnv []string `json:"include_env,omitempty"`
}

// CatalogTemplateExport is a running deployment written as a flat catalog
// template. Import Package when present, otherwise YAML. The YAML is also a preview;
// its comments state what Notes state: each note is a stable code and the
// values a client interpolates into its own text. Saveable is false when a tested
// operation failed, and then the document is for inspection only.
type CatalogTemplateExport struct {
	ModelID     string                 `json:"model_id"`
	SpecName    string                 `json:"spec_name"`
	YAML        string                 `json:"yaml"`
	Verified    bool                   `json:"verified"`
	Saveable    bool                   `json:"saveable"`
	Checks      []CatalogTemplateCheck `json:"checks"`
	Notes       []messages.Warning     `json:"notes"`
	ExcludedEnv []string               `json:"excluded_env"`
	Evidence    string                 `json:"evidence"`

	// SaveDigest stays inside the server. A managed deployment binds its
	// approved export to the caller, launch and origin through SaveToken.
	SaveDigest string `json:"-"`
	Managed    bool   `json:"managed,omitempty"`
	SaveToken  string `json:"save_token,omitempty"`

	// Package is the importable gzip archive when the launch uses assets.
	Package []byte `json:"package_base64,omitempty"`
}

// CatalogTemplateCheck is one operation the export sent a request for, or
// lists without one (ADR 0067). ID is always "operation_reply"; Operation
// names the operation. Status is pass, fail or skip (no request sent: Code
// says why). Code and Params render the text; Message is its English
// fallback; Evidence is what the gateway answered instead of an answer.
type CatalogTemplateCheck struct {
	ID        string                     `json:"id"`
	Operation string                     `json:"operation"`
	Status    string                     `json:"status"`
	Code      string                     `json:"code"`
	Params    CatalogTemplateCheckParams `json:"params"`
	Message   string                     `json:"message"`
	Evidence  string                     `json:"evidence,omitempty"`
}

// CatalogTemplateCheckParams are the values the text of a check's code
// interpolates.
type CatalogTemplateCheckParams struct {
	Operation  string `json:"operation"`
	Endpoint   string `json:"endpoint,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}
