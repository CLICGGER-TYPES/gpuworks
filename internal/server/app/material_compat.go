package app

import (
	"gpuworks.ai/gpuworks/internal/server/materials"
)

// MaterialClass and class constants re-exported from internal/server/materials
// for callers that reach them through package app.
type MaterialClass = materials.MaterialClass

const (
	MaterialMasterSecret    = materials.MaterialMasterSecret
	MaterialMemberIdentity  = materials.MaterialMemberIdentity
	MaterialCatalogPackage  = materials.MaterialCatalogPackage
	MaterialRuntimeAsset    = materials.MaterialRuntimeAsset
	MaterialOfflineImage    = materials.MaterialOfflineImage
	MaterialBenchmarkInput  = materials.MaterialBenchmarkInput
	MaterialBenchmarkDetail = materials.MaterialBenchmarkDetail
	MaterialModelLogo       = materials.MaterialModelLogo
	MaterialSSHHostKeys     = materials.MaterialSSHHostKeys
	MaterialAgentOverride   = materials.MaterialAgentOverride
	MaterialBatchFile       = materials.MaterialBatchFile
	MaterialCatalogOriginal = materials.MaterialCatalogOriginal
)

const (
	enrollmentDirectory     = materials.EnrollmentDirectory
	batchFileDirectory      = materials.BatchFileDirectory
	materialReproofInterval = materials.ReproofInterval
)

var (
	requiredMaterialClasses = materials.RequiredClasses
	ErrBackupSourceChanged  = materials.ErrBackupSourceChanged
)

func CreateMaterialBackup(dest string, sources map[string]string) error {
	return materials.CreateMaterialBackup(dest, sources)
}

func PreviewMaterialBackup(voters int, sourceDir, backupDir string) (bool, error) {
	return materials.PreviewMaterialBackup(voters, sourceDir, backupDir)
}

func validMaterialConsumerPath(class MaterialClass, name string) bool {
	return materials.ValidConsumerPath(class, name)
}
