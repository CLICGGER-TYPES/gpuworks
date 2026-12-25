package dto

import "time"

// DefaultAddresses are the server-computed prefill base URLs by listener
// function (ADR 0153 decision 7). When access_address is unset, the console
// manifest omits this object and the console falls back to window.location.origin.
type DefaultAddresses struct {
	Agent   string `json:"agent"`
	Console string `json:"console"`
	Gateway string `json:"gateway"`
}

// AccessAddressRequest is the body of POST /api/v1/access-address/check and
// PUT /api/v1/access-address.
type AccessAddressRequest struct {
	URL string `json:"url"`
}

// AccessAddressCheckParams carries typed parameters for ACCESS_ADDRESS_* and
// batch-retry codes (ADR 0153 decision 3).
type AccessAddressCheckParams struct {
	Field   string   `json:"field,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Host    string   `json:"host,omitempty"`
	Member  string   `json:"member,omitempty"`
	Members []string `json:"members,omitempty"`
	Status  int      `json:"status,omitempty"`
	Refusal string   `json:"refusal,omitempty"`
	Count   int      `json:"count,omitempty"`
}

// AccessAddressCheckItem is one step's structured outcome in the 7-step check.
type AccessAddressCheckItem struct {
	ID      string                    `json:"id"`
	Status  string                    `json:"status"`
	Code    string                    `json:"code,omitempty"`
	Params  *AccessAddressCheckParams `json:"params,omitempty"`
	Message string                    `json:"message,omitempty"`
}

// AccessAddressCheck is the response of POST /api/v1/access-address/check and
// the check section of GET / PUT /api/v1/access-address.
type AccessAddressCheck struct {
	OK        bool                     `json:"ok"`
	URL       string                   `json:"url"`
	CheckedAt time.Time                `json:"checked_at"`
	Holder    string                   `json:"holder,omitempty"`
	Items     []AccessAddressCheckItem `json:"items"`
}

// AccessAddressNodeSample is one node sample inside a convergence state bucket.
type AccessAddressNodeSample struct {
	NodeUUID string `json:"node_uuid"`
	NodeName string `json:"node_name"`
	Code     string `json:"code,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Reverts  int    `json:"reverts,omitempty"`
}

// AccessAddressConvergenceBucket holds the count and up to 20 sample nodes for
// one convergence state.
type AccessAddressConvergenceBucket struct {
	State   string                    `json:"state"`
	Count   int                       `json:"count"`
	Samples []AccessAddressNodeSample `json:"samples"`
}

// AccessAddressConvergence summarizes agent convergence progress.
type AccessAddressConvergence struct {
	Known   int                              `json:"known"`
	Total   int                              `json:"total"`
	Buckets []AccessAddressConvergenceBucket `json:"buckets"`
}

// AccessAddressEntry describes one Kubernetes or Slurm entry's access-address state.
type AccessAddressEntry struct {
	Kind        string   `json:"kind"`
	UUID        string   `json:"uuid"`
	Name        string   `json:"name"`
	ServerURL   string   `json:"server_url"`
	Managed     bool     `json:"managed"`
	NeedsApply  bool     `json:"needs_apply"`
	Status      string   `json:"status"`
	Code        string   `json:"code,omitempty"`
	FailedNodes []string `json:"failed_nodes,omitempty"`
	Command     string   `json:"command,omitempty"`
}

// AccessAddressStatus is the response of GET /api/v1/access-address.
type AccessAddressStatus struct {
	URL               string                   `json:"url"`
	Check             *AccessAddressCheck      `json:"check,omitempty"`
	Holder            string                   `json:"holder,omitempty"`
	PinCount          int                      `json:"pin_count"`
	PinsLastChangedAt *time.Time               `json:"pins_last_changed_at,omitempty"`
	Convergence       AccessAddressConvergence `json:"convergence"`
	Entries           []AccessAddressEntry     `json:"entries"`
}

// AccessAddressSaveResponse is the response of PUT /api/v1/access-address.
type AccessAddressSaveResponse struct {
	URL                 string               `json:"url"`
	Check               AccessAddressCheck   `json:"check"`
	Holder              string               `json:"holder,omitempty"`
	PinCount            int                  `json:"pin_count"`
	PinsLastChangedAt   *time.Time           `json:"pins_last_changed_at,omitempty"`
	HTTPSNodesStaying   int                  `json:"https_nodes_staying"`
	HTTPSEntriesStaying int                  `json:"https_entries_staying"`
	ManualKubeEntries   []AccessAddressEntry `json:"manual_kube_entries,omitempty"`
	ManualSlurmEntries  []AccessAddressEntry `json:"manual_slurm_entries,omitempty"`
}

// AccessAddressRetryRequest is the body of POST /api/v1/access-address/retry,
// following docs/dev/batch-operations.md (explicit node_uuids or filter="reverted"
// with expected_total).
type AccessAddressRetryRequest struct {
	NodeUUIDs     []string `json:"node_uuids,omitempty"`
	Filter        string   `json:"filter,omitempty"`
	ExpectedTotal *int     `json:"expected_total,omitempty"`
}

// AccessAddressRetryItem is one node's result in a batch retry.
type AccessAddressRetryItem struct {
	NodeUUID string                    `json:"node_uuid"`
	OK       bool                      `json:"ok"`
	Code     string                    `json:"code,omitempty"`
	Params   *AccessAddressCheckParams `json:"params,omitempty"`
	Message  string                    `json:"message,omitempty"`
}

// AccessAddressRetryResponse is the response of POST /api/v1/access-address/retry.
type AccessAddressRetryResponse struct {
	Items     []AccessAddressRetryItem `json:"items"`
	Total     int                      `json:"total"`
	Succeeded int                      `json:"succeeded"`
	Failed    int                      `json:"failed"`
}
