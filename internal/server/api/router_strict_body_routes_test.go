package api

// A write route that does not answer a body key no request declares with
// REQUEST_FIELD_UNKNOWN on the key's name, what it answers instead (status
// and code, as TestNoWriteRouteTakesABodyKeyItDoesNotDeclare's fixture
// reaches it) and why that is not a request field being ignored. A route
// that reads a JSON body by the request body rules is not listed: it refuses
// the probe by name. One that answers anything other than what is listed
// here fails the test, so a route that drops the key and then fails on
// something else is caught; one that starts refusing the probe by name must
// be taken off the list.
type probeAnswer struct {
	status int
	code   string
	reason string
}

const (
	reasonNoBody       = "takes no body"
	reasonAgentBody    = "an agent's body, read leniently by design (jsonBody.FromAgent): newer agents may send keys an older server predates"
	reasonRefusedFirst = "refused before its body is read: the fixture lacks the service, resource or state the route checks first"
)

var writeRoutesThatDoNotReadTheProbe = map[string]probeAnswer{
	"PATCH /api/v1/nodes/{uuid}/accelerator":                    {503, "NODE_RPC_UNAVAILABLE", reasonRefusedFirst},
	"PATCH /api/v1/nodes/{uuid}/runtime":                        {503, "NODE_RPC_UNAVAILABLE", reasonRefusedFirst},
	"PATCH /api/v1/storages/{id}/node-overrides":                {400, "STORAGE_TYPE_INVALID", reasonRefusedFirst},
	"POST /api/v1/agent-upgrades":                               {503, "AGENT_UPGRADE_REFUSED", reasonRefusedFirst},
	"POST /api/v1/agent-upgrades/preview":                       {503, "AGENT_UPGRADE_REFUSED", reasonRefusedFirst},
	"POST /api/v1/agent-upgrades/{id}/continue-preview":         {503, "AGENT_UPGRADE_REFUSED", reasonRefusedFirst},
	"POST /api/v1/agent-upgrades/{id}/items/{uuid}/release":     {503, "AGENT_UPGRADE_REFUSED", reasonRefusedFirst},
	"POST /api/v1/agent-upgrades/{id}/stop":                     {503, "AGENT_UPGRADE_REFUSED", reasonRefusedFirst},
	"POST /api/v1/ai/ask":                                       {503, "AI_ENDPOINT_NOT_CONFIGURED", reasonRefusedFirst},
	"POST /api/v1/auth/activity":                                {204, "", reasonNoBody},
	"POST /api/v1/auth/mfa/totp/enrollment":                     {503, "MFA_UNAVAILABLE", reasonNoBody},
	"POST /api/v1/batches":                                      {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/batches/{id}/cancel":                          {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/benchmarks/datasets/import":                   {400, "BAD_REQUEST", "not a JSON body: a JSONL dataset, read line by line"},
	"POST /api/v1/benchmarks/probe":                             {503, "BENCHMARK_AGENT_RPC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/benchmarks/tokenizers/import":                 {503, "BENCHMARK_ARTIFACT_DIR_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/benchmarks/{id}/cancel":                       {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/community/copies/{id}/clone":                  {400, "IDEMPOTENCY_KEY_REQUIRED", reasonRefusedFirst},
	"POST /api/v1/community/imports":                            {403, "COMMUNITY_OFFLINE", reasonRefusedFirst},
	"POST /api/v1/community/imports/resolve-link":               {403, "COMMUNITY_OFFLINE", reasonRefusedFirst},
	"POST /api/v1/deployments/preflight":                        {503, "NODE_RPC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/deployments/{id}/catalog-template":            {404, "", reasonRefusedFirst},
	"POST /api/v1/deployments/{id}/sleep":                       {400, "SLEEP_NOT_ENABLED", reasonNoBody},
	"POST /api/v1/deployments/{id}/start":                       {200, "", reasonNoBody},
	"POST /api/v1/deployments/{id}/stop":                        {200, "", reasonNoBody},
	"POST /api/v1/deployments/{id}/wake":                        {400, "SLEEP_NOT_ENABLED", reasonNoBody},
	"POST /api/v1/deployments/{id}/wake-on-request":             {400, "SLEEP_NOT_ENABLED", reasonNoBody},
	"POST /api/v1/diagnostics/bundles":                          {404, "DIAGNOSTICS_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/diagnostics/debug-session":                    {404, "DIAGNOSTICS_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/experience/password":                          {404, "EXPERIENCE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/experience/reset":                             {404, "EXPERIENCE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/images/sync":                                  {200, "", reasonNoBody},
	"POST /api/v1/images/{id}/nodes/{uuid}/cancel":              {503, "IMAGE_SYNC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/images/{id}/nodes/{uuid}/inspect":             {503, "IMAGE_INSPECTION_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/images/{id}/nodes/{uuid}/sync/probe":          {503, "IMAGE_SYNC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/inference-templates/evaluate":                 {200, "", "not a JSON body: a YAML catalog, answered with its own validation errors"},
	"POST /api/v1/inference-templates/import":                   {400, "CATALOG_INVALID", "not a JSON body: a YAML catalog, refused by the catalog reader"},
	"POST /api/v1/inference-templates/official":                 {400, "OFFICIAL_CATALOG_PACKAGE_REQUIRED", "not a JSON body: a .tar.gz catalog package"},
	"POST /api/v1/inference-templates/sync":                     {400, "OFFICIAL_CATALOG_NEEDS_NEWER_SERVER", reasonRefusedFirst},
	"POST /api/v1/instances/{uuid}/restart":                     {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/instances/{uuid}/sleep":                       {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/instances/{uuid}/wake":                        {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/kube/clusters/{uuid}/revoke":                  {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/kube/conflict":                                {400, "FIELD_INVALID", reasonAgentBody},
	"POST /api/v1/kube/enroll":                                  {400, "BAD_REQUEST", reasonAgentBody},
	"POST /api/v1/mcp":                                          {403, "MCP_DISABLED", reasonRefusedFirst},
	"POST /api/v1/models/local":                                 {503, "NODE_RPC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/models/local/preview":                         {503, "NODE_RPC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/models/{id}/copy":                             {503, "MODEL_SYNC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/models/{id}/nodes/{uuid}/sync":                {503, "MODEL_SYNC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/models/{id}/nodes/{uuid}/sync/cancel":         {503, "MODEL_SYNC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/models/{id}/nodes/{uuid}/sync/probe":          {503, "MODEL_SYNC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/models/{id}/register-path":                    {503, "NODE_RPC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/nodes/install":                                {503, "NODE_INSTALLER_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/nodes/precheck":                               {503, "NODE_PRECHECK_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/nodes/{uuid}/doctor":                          {503, "NODE_RPC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/nodes/{uuid}/evict":                           {409, "NODE_SCHEDULABLE", reasonNoBody},
	"POST /api/v1/nodes/{uuid}/recovery/probe":                  {503, "NODE_RECOVERY_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/nodes/{uuid}/runtime/restart":                 {409, "RUNTIME_RESTART_FAILED", reasonRefusedFirst},
	"POST /api/v1/nodes/{uuid}/token/regenerate":                {200, "", reasonNoBody},
	"POST /api/v1/nodes/{uuid}/upgrade":                         {503, "NODE_RPC_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/plugins/install":                              {503, "PLUGINS_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/plugins/overrides":                            {503, "PLUGINS_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/plugins/{id}/disable":                         {503, "PLUGINS_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/plugins/{id}/enable":                          {503, "PLUGINS_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/plugins/{id}/restart":                         {503, "PLUGINS_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/plugins/{id}/rollback":                        {503, "PLUGINS_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/plugins/{id}/upgrade":                         {503, "PLUGINS_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/providers":                                    {503, "SERVICE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/providers/test":                               {503, "SERVICE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/providers/{id}/install":                       {503, "SERVICE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/providers/{id}/instances":                     {503, "SERVICE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/providers/{id}/instances/{externalID}/power":  {503, "SERVICE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/providers/{id}/instances/{externalID}/resize": {503, "SERVICE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/providers/{id}/sync":                          {503, "SERVICE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/providers/{id}/test":                          {503, "SERVICE_UNAVAILABLE", reasonRefusedFirst},
	"POST /api/v1/pull/credentials/{id}/test":                   {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/pull/registry-credentials":                    {410, "SETTING_REMOVED", reasonRefusedFirst},
	"POST /api/v1/pull/registry-credentials/{id}/test":          {410, "SETTING_REMOVED", reasonRefusedFirst},
	"POST /api/v1/slurm/clusters/{uuid}/revoke":                 {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/slurm/enroll":                                 {400, "BAD_REQUEST", reasonAgentBody},
	"POST /api/v1/slurm/gpu-nodes":                              {401, "AUTHENTICATION_REQUIRED", reasonAgentBody},
	"POST /api/v1/ssh-key/rotate":                               {500, "INTERNAL_ERROR", reasonRefusedFirst},
	"POST /api/v1/storages/{id}/cache/reconcile":                {400, "STORAGE_TYPE_INVALID", reasonRefusedFirst},
	"POST /api/v1/storages/{id}/import":                         {400, "STORAGE_TYPE_INVALID", reasonRefusedFirst},
	"POST /api/v1/storages/{id}/scan":                           {400, "STORAGE_TYPE_INVALID", reasonRefusedFirst},
	"POST /api/v1/telemetry/export/test":                        {404, "NOT_FOUND", reasonRefusedFirst},
	"POST /api/v1/tenants/{id}/enable":                          {200, "", reasonNoBody},
	"POST /api/v1/updates/prefetch":                             {204, "", reasonNoBody},
	"POST /api/v1/updates/server":                               {400, "SERVER_UPGRADE_SELECTION_INVALID", "an undeclared key is SERVER_UPGRADE_SELECTION_INVALID (readUpgradeSelection, one of the budgeted hand decoders)"},
	"POST /api/v1/updates/server/upload":                        {409, "SERVER_UPGRADE_UNAVAILABLE", "not a JSON body: a server archive"},
	"PUT /api/v1/data-retention":                                {404, "NOT_FOUND", reasonRefusedFirst},
	"PUT /api/v1/deployments/{id}/pd":                           {400, "PD_NOT_PD", reasonRefusedFirst},
	"PUT /api/v1/deployments/{id}/schedule/{sid}":               {404, "NOT_FOUND", reasonRefusedFirst},
	"PUT /api/v1/nodes/{uuid}/network":                          {410, "SETTING_REMOVED", reasonRefusedFirst},
	"PUT /api/v1/priority-classes/{name}/default":               {404, "PRIORITY_CLASS_NOT_FOUND", reasonRefusedFirst},
	"PUT /api/v1/providers/{id}":                                {503, "SERVICE_UNAVAILABLE", reasonRefusedFirst},
	"PUT /api/v1/pull/registry-credentials/{id}":                {410, "SETTING_REMOVED", reasonRefusedFirst},
	"PUT /api/v1/settings/{key}":                                {200, "", "an untyped setting stores the document whole"},
	"PUT /api/v1/storages/{id}/files/upload":                    {403, "STORAGE_FILE_REGION_READONLY", "not a JSON body: a file stream"},
	"PUT /api/v1/telemetry/export":                              {404, "NOT_FOUND", reasonRefusedFirst},
}
