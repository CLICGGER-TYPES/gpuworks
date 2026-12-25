package store

import "slices"

// The business settings a single server keeps in server.yaml and a member of
// a control plane cluster keeps in the replicated database, one settings row
// each, so every member acts on the same values whichever member saved them
// (ADR 0120 decision 6). A single server never writes them. Their values and
// how they are read are package clustersettings'. Each row is platform data
// (ADR 0094 decision 9: Setting is platform-owned).
const (
	// SettingUpdateChannel holds server.yaml's update_channel as a JSON
	// string; "" follows the build's channel.
	SettingUpdateChannel SettingKey = "update_channel"
	// SettingAutoCheckUpdates holds server.yaml's auto_check_updates as a
	// JSON boolean.
	SettingAutoCheckUpdates SettingKey = "auto_check_updates"
	// SettingUsageReport holds server.yaml's usage_report as a JSON boolean.
	SettingUsageReport SettingKey = "usage_report"
	// SettingOutboundPolicy holds server.yaml's outbound_restrict_private_hosts
	// and outbound_allow_private_hosts as one JSON object
	// (clustersettings.OutboundPolicy).
	SettingOutboundPolicy SettingKey = "outbound_policy"
	// SettingAuthPolicy holds server.yaml's auth.local_password and
	// auth.external.provision as one JSON object (clustersettings.AuthPolicy).
	SettingAuthPolicy SettingKey = "auth_policy"
	// SettingSessionPolicy holds server.yaml's session_idle_timeout and
	// session_max_lifetime as one JSON object (clustersettings.SessionPolicy).
	SettingSessionPolicy SettingKey = "session_policy"
)

// ServerFileSettingKeys are the server.yaml business setting rows a cluster
// keeps in the replicated database.
func ServerFileSettingKeys() []SettingKey {
	return []SettingKey{
		SettingUpdateChannel, SettingAutoCheckUpdates, SettingUsageReport,
		SettingOutboundPolicy, SettingAuthPolicy, SettingSessionPolicy,
	}
}

// IsServerFileSetting reports one of the server.yaml setting rows a cluster
// keeps in the replicated database (ADR 0120 decision 6).
func IsServerFileSetting(key SettingKey) bool { return slices.Contains(ServerFileSettingKeys(), key) }
