package deployment

import "gpuworks.ai/gpuworks/internal/server/store"

// Managed reads the deployment's lineage; one that cannot be read is not
// known to be managed, and the clone itself is judged again (CloneDeployment).
func (l StoreRows) Managed(dep *store.Deployment) bool {
	managed, err := l.st.ManagedDeploymentsAcrossTenants([]*store.Deployment{dep})
	return err == nil && managed[dep.ID]
}

// Managed is the deployment's lineage as the list read it. What a deployment
// was launched from never changes, so a page does not read it again.
func (l *ListRows) Managed(dep *store.Deployment) bool { return l.managed[dep.ID] }
