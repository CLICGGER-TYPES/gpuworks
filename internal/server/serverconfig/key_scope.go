package serverconfig

// Scope is where the value of a top-level server.yaml key lives on a member
// of a control plane cluster (ADR 0120 decision 6).
type Scope int

const (
	// PerMember is the member's own: it describes this host, this process
	// or how this member is reached, and each member reads it from its own
	// server.yaml. Changing it on a cluster is done on each member's host.
	PerMember Scope = iota + 1
	// Replicated is one value for the whole cluster, held in the replicated
	// database as a settings row (package replicated); the member's
	// server.yaml only seeds the row the cluster does not have yet.
	Replicated
)

// KeyScope is one top-level key's scope: Setting names the settings row of a
// Replicated key, Reason says why a PerMember key is the member's own.
type KeyScope struct {
	Scope   Scope
	Setting string
	Reason  string
}

func perMember(reason string) KeyScope { return KeyScope{Scope: PerMember, Reason: reason} }
func replicated(setting string) KeyScope {
	return KeyScope{Scope: Replicated, Setting: setting}
}

// KeyScopes is the scope of every top-level key of File, by key.
func KeyScopes() map[string]KeyScope {
	out := make(map[string]KeyScope, len(keyScopes))
	for k, v := range keyScopes {
		out[k] = v
	}
	return out
}

// keyScopes registers every top-level key of File. A key added to File
// without a row here fails TestEveryServerYAMLKeyHasAScope: a new business
// setting belongs in the replicated database (a settings row read through
// package replicated), not in server.yaml, unless it describes the member
// itself.
var keyScopes = map[string]KeyScope{
	"listen":                          perMember("where this host accepts connections"),
	"data_dir":                        perMember("this host's directory"),
	"log":                             perMember("this process's own log output"),
	"trusted_proxies":                 perMember("the proxies in front of this member, by address"),
	"trusted_origins":                 perMember("the console origins this member is reached through behind its trusted proxies"),
	"proxy_protocol_from":             perMember("the entries that connect to this member, by address (ADR 0117)"),
	"tls_cert_file":                   perMember("a file on this host"),
	"tls_key_file":                    perMember("a file on this host"),
	"outbound_restrict_private_hosts": replicated("outbound_policy"),
	"outbound_allow_private_hosts":    replicated("outbound_policy"),
	"storage_probe_roots":             perMember("the roots this host's startup check compares stored paths against"),
	"storage_denied_paths":            perMember("the host directories this member denies to storages"),
	// metrics_retention seeds the data retention setting on the first start;
	// the setting decides from then on.
	"metrics_retention":     replicated("data_retention"),
	"peer_relay":            perMember("bounds on this process's archive forwarding"),
	"session_idle_timeout":  replicated("session_policy"),
	"session_max_lifetime":  replicated("session_policy"),
	"udocker_bundle_source": perMember("a file on this host"),
	"ssh_proxy":             perMember("a proxy this host reaches nodes through"),
	"update_channel":        replicated("update_channel"),
	"auto_check_updates":    replicated("auto_check_updates"),
	"usage_report":          replicated("usage_report"),
	"extensions":            perMember("each module's own section, scoped by the module that decodes it"),
	"plugins":               perMember("the plugin trust files and policy local to this host"),
	"auth":                  replicated("auth_policy"),
}
