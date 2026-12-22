package cloud

// Node is the narrow node projection Cloud onboarding and resource claim
// operations need from the main store.
type Node struct {
	ID         uint
	UUID       string
	State      string
	ServerURL  string
	GPUCount   int
	MemTotalKB int64
	OwnedGPUs  []GPU
}

// GPU is one owned GPU projection needed by resourceclaim.
type GPU struct {
	Index   int
	PCIeBDF string
}

// DriverStore is the narrow store surface ZStack Cloud needs so
// internal/server/provider/zstack/cloud does not import internal/server/store.
type DriverStore interface {
	CloudLedger() *Store
	NodeByUUID(uuid string) (Node, error)
	NodeWithOwnedGPUs(uuid string) (Node, error)
	InstanceExists(uuid string) (bool, error)
	HostNodeByToken(nodeToken string) (nodeUUID string, providerID uint, err error)
}
