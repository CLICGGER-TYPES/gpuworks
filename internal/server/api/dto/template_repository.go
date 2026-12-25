package dto

// TemplateRepository describes the selected source. Trust roots and the
// contents of a catalog never appear in a settings response.
type TemplateRepository struct {
	Mode               string   `json:"mode"`
	Revision           string   `json:"revision"`
	HubID              string   `json:"hub_id"`
	Endpoint           string   `json:"endpoint"`
	MarketOrigin       string   `json:"market_origin"`
	FlitAIEndpoint     string   `json:"flitai_endpoint"`
	FlitAIOrigin       string   `json:"flitai_origin"`
	PrivateOnly        bool     `json:"private_only"`
	Enabled            bool     `json:"enabled"`
	TrustedHubs        []string `json:"trusted_hubs"`
	OfflineHub         string   `json:"offline_hub"`
	OfflineCount       int      `json:"offline_count"`
	OfflineExpiresAt   string   `json:"offline_expires_at"`
	OfflineUnavailable bool     `json:"offline_unavailable"`
	ReadOnly           bool     `json:"read_only"`
}

// TemplateRepositoryUpdate changes the single active source. Trust is an
// independently delivered public trust.json, never a part of the ZIP.
type TemplateRepositoryUpdate struct {
	Mode         string `json:"mode"`
	Revision     string `json:"revision"`
	Enabled      bool   `json:"enabled"`
	HubID        string `json:"hub_id,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	MarketOrigin string `json:"market_origin,omitempty"`
	Trust        string `json:"trust,omitempty"`
}

// TemplateCatalogLimit bounds both the uploaded ZIP and its total contents.
const TemplateCatalogLimit = 128 << 20
