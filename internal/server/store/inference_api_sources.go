package store

// ModelOperationsJSON returns the model's persisted editable operations JSON,
// satisfying inferenceapi.OperationsSource without coupling inferenceapi to store.
func (m *Model) ModelOperationsJSON() string {
	if m == nil {
		return ""
	}
	return m.Operations
}

// DeploymentModelID returns the deployment's model ID, satisfying
// inferenceapi.DeploymentModelSource without coupling inferenceapi to store.
func (d *Deployment) DeploymentModelID() uint {
	if d == nil {
		return 0
	}
	return d.ModelID
}

// DeploymentSelectionSnapshot returns the deployment's catalog selection snapshot,
// satisfying inferenceapi.DeploymentSnapshotSource without coupling inferenceapi to store.
func (d *Deployment) DeploymentSelectionSnapshot() string {
	if d == nil {
		return ""
	}
	return d.CatalogSelectionSnapshot
}

// DeploymentTemplateSpec returns the deployment's template spec coordinates,
// satisfying inferenceapi.TemplateSpecSource without coupling inferenceapi to store.
func (d *Deployment) DeploymentTemplateSpec() (uint, string, string) {
	if d == nil {
		return 0, "", ""
	}
	return d.TemplateID, d.TemplateSpecSource, d.TemplateSpecName
}

// ModelOperations reads a model's persisted operations JSON by ID, satisfying
// inferenceapi.ModelOperationsReader without coupling inferenceapi to store.
func (s *Store) ModelOperations(modelID uint) (string, error) {
	if s == nil || modelID == 0 {
		return "", ErrNotFound
	}
	model, err := s.GetModel(modelID)
	if err != nil {
		return "", err
	}
	return model.Operations, nil
}
