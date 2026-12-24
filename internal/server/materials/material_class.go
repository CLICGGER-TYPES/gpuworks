package materials

import (
	"path"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// MaterialClass identifies a source of durable application bytes. A consumer
// must account for every class, including classes with no current references.
// The classes are defined once, with the data directory paths they are read
// from, in internal/server/memberdata; the registry is untagged so the backup
// coverage guard runs in every build.
type MaterialClass = memberdata.Class

const (
	MaterialMasterSecret    = memberdata.ClassMasterSecret
	MaterialMemberIdentity  = memberdata.ClassMemberIdentity
	MaterialCatalogPackage  = memberdata.ClassCatalogPackage
	MaterialRuntimeAsset    = memberdata.ClassRuntimeAsset
	MaterialOfflineImage    = memberdata.ClassOfflineImage
	MaterialBenchmarkInput  = memberdata.ClassBenchmarkInput
	MaterialBenchmarkDetail = memberdata.ClassBenchmarkDetail
	MaterialModelLogo       = memberdata.ClassModelLogo
	MaterialSSHHostKeys     = memberdata.ClassSSHHostKeys
	MaterialAgentOverride   = memberdata.ClassAgentOverride
	// MaterialBatchFile is a batch input, output or error file (ADR 0120
	// decision 1), read at batch-files/<file id>.
	MaterialBatchFile = memberdata.ClassBatchFile
	// MaterialCatalogOriginal is a template file as its marketplace
	// publisher signed it.
	MaterialCatalogOriginal = memberdata.ClassCatalogOriginal
)

// ManifestClasses is what a material manifest names
// (memberdata.ManifestClasses).
var ManifestClasses = memberdata.ManifestClasses()

// RequiredClasses is every material class.
var RequiredClasses = memberdata.MaterialClasses()

// EnrollmentDirectory holds the cluster enrollment bundle under the data
// directory.
const EnrollmentDirectory = "cluster-enrollment"

// BatchFileDirectory holds the batch files' bytes under the data directory,
// one file per id.
const BatchFileDirectory = "batch-files"

// ValidConsumerPath reports whether name is where a consumer of
// class reads its material, by the class's rule in the member data registry
// (memberdata.ConsumerPath).
func ValidConsumerPath(class MaterialClass, name string) bool {
	if name == "" || strings.ContainsAny(name, "\\\x00") || path.IsAbs(name) || path.Clean(name) != name || name == "." || name == ".." || strings.HasPrefix(name, "../") {
		return false
	}
	return memberdata.ConsumerPath(class, name)
}
