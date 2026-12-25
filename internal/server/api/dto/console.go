package dto

// ConsoleManifest is GET /api/v1/console/manifest: what the console shell
// shows beyond its own pages. Every value is decided by the server; the
// console renders it and computes nothing. A server that adds nothing answers
// its edition, three empty arrays and the viewer's actions.
type ConsoleManifest struct {
	// Edition names the server build for display only.
	Edition  string            `json:"edition"`
	Features []ConsoleFeature  `json:"features"`
	Nav      []NavContribution `json:"nav"`
	Banners  []ConsoleBanner   `json:"banners"`
	// Platform is the limit on the whole server; absent while nothing is
	// limited.
	Platform *ConsolePlatform `json:"platform,omitempty"`
	// Actions are the core actions ("deployments.create", ...) the viewer
	// may take now, in the vocabulary's order: its role ceiling less the
	// action restrictions extensions pushed (ADR 0101 decision 11). The
	// console hides what is not listed and decides nothing itself.
	Actions []string `json:"actions"`
	// ExperienceAvailable is true when this server offers the experience
	// environment; omitted (false) on a control-plane cluster member or when no
	// experience launcher is wired (ADR 0120 decision 6.5).
	ExperienceAvailable bool `json:"experience_available,omitempty"`
	// TenantsAvailable is true when the console offers the tenants page to
	// the viewer: it may manage tenants (tenants.manage) and a tenant can be
	// created now or one besides the default tenant exists (ADR 0136
	// decision 11.7); omitted (false) otherwise. The console offers the
	// tenants menu entry and the tenants page by it and judges nothing
	// itself.
	TenantsAvailable bool `json:"tenants_available,omitempty"`
	// TenantShown is true when the console names the viewer's tenant (the
	// account menu): the viewer is outside the default tenant, a tenant can
	// be created now, or one besides the default tenant exists (ADR 0136
	// decision 11.10); omitted (false) otherwise, so an installation that
	// has only the default tenant and can create no other never shows it.
	TenantShown bool `json:"tenant_shown,omitempty"`
	// LeaderChangeNotice is true on a control-plane cluster member while the
	// latest leader change is worth raising to the viewer (LeaderChange.Notice,
	// ADR 0120 decision 8); omitted (false) otherwise, and always on a single
	// server. The console opens the change event stream for the notice, which
	// carries the change, only while it is true.
	LeaderChangeNotice bool `json:"leader_change_notice,omitempty"`
	// DefaultAddresses are the server-computed prefill addresses by listener
	// function when access_address is set (ADR 0153 decision 7); omitted when
	// access_address is unset.
	DefaultAddresses *DefaultAddresses `json:"default_addresses,omitempty"`
}

// ConsolePlatform is a limit on the whole server.
type ConsolePlatform struct {
	// Access is growth_refused (pages and features work; new nodes,
	// deployments and scale-ups, and starts and restarts that place
	// instances anew, are refused), read_only (pages show, changes are
	// refused) or locked (pages show, changes and inference are refused).
	Access string `json:"access"`
	// Link is the console page where an administrator lifts the limit
	// (absent for anyone else), and
	// Action what the control that opens it says, rendered from its code;
	// absent leaves the console's own wording.
	Link   string          `json:"link,omitempty"`
	Action *ProductMessage `json:"action,omitempty"`
	// Message explains the limit, rendered from its code.
	Message ProductMessage `json:"message"`
}

// ConsoleFeature is one optional feature's availability, sorted by key.
type ConsoleFeature struct {
	Key string `json:"key"`
	// Access is full, read_only, locked or hidden. The console hides a
	// hidden feature, shows a locked one with Link, and offers no writes on
	// a read-only one.
	Access string `json:"access"`
	// Presentation is promote (shown when unavailable) or hidden.
	Presentation string `json:"presentation"`
	// Link is where the console sends a user about an unavailable feature.
	Link string `json:"link,omitempty"`
	// Message explains the current access, rendered from its code.
	Message *ProductMessage `json:"message,omitempty"`
	Limits  []FeatureLimit  `json:"limits"`
}

// FeatureLimit is one quantity a feature is available up to; a nil Max is
// unlimited.
type FeatureLimit struct {
	Dim string `json:"dim"`
	Max *int64 `json:"max"`
}

// NavContribution is a menu entry an extension adds to a console menu group.
type NavContribution struct {
	ID string `json:"id"`
	// Group is the id of the menu group the entry joins.
	Group string `json:"group"`
	// LabelKey is the i18n key of the entry's label.
	LabelKey string `json:"label_key"`
	Icon     string `json:"icon,omitempty"`
	// Route is the console path the entry opens.
	Route string `json:"route"`
	// Feature names the feature whose access the entry follows; empty for
	// an entry every server with the extension shows.
	Feature string `json:"feature,omitempty"`
}

// ConsoleBanner is a notice shown above every console page.
type ConsoleBanner struct {
	ID string `json:"id"`
	// Severity is info, warning or danger.
	Severity string         `json:"severity"`
	Message  ProductMessage `json:"message"`
	Link     string         `json:"link,omitempty"`
	// AckKey, when present, lets a viewer acknowledge the banner: the
	// console offers an acknowledge control and, once it is used, no longer
	// shows a banner with this key to that viewer. The source chooses the
	// key, so a banner that should be raised again (a new stage, a new
	// deadline) carries a new key; one without a key is never acknowledged.
	// The format is api.BannerAckKeyPattern: 1 to 128 characters of letters,
	// digits and "._:-", starting with a letter or digit; a time in a key is
	// written in UTC with "Z" (RFC 3339 "2027-01-01T00:00:00Z"), since an
	// offset's "+" is outside it. The manifest drops a key that does not
	// match, quietly: the banner is still shown, but cannot be acknowledged.
	AckKey string `json:"ack_key,omitempty"`
}
