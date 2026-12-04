package proto

// ContainerResources is a launch's container CPU and memory limits as the
// server resolved them, with the layer each came from (ADR 0121). A zero
// value is no limit on that resource; a launch with no limit on either
// carries none of this (ResolvedLaunch.Resources is nil).
type ContainerResources struct {
	// CPUMillis is the CPU quota in millicores (a CFS quota, not pinning).
	CPUMillis int64 `json:"cpu_millis,omitempty"`
	// MemoryBytes is the hard memory limit. The container gets no swap
	// beyond it.
	MemoryBytes int64 `json:"memory_bytes,omitempty"`
	// CPUSource and MemorySource name the layer each value came from
	// (ContainerResourceSource*).
	CPUSource    string `json:"cpu_source,omitempty"`
	MemorySource string `json:"memory_source,omitempty"`
}

// The layers a container resource limit is taken from, in precedence order,
// and none when no layer states one.
const (
	ContainerResourceSourceDeployment  = "deployment"
	ContainerResourceSourceTemplate    = "template"
	ContainerResourceSourceSiteDefault = "site_default"
	ContainerResourceSourceNone        = "none"
)

// Limited reports whether r limits the CPU or the memory.
func (r *ContainerResources) Limited() bool {
	return r != nil && (r.CPUMillis > 0 || r.MemoryBytes > 0)
}
