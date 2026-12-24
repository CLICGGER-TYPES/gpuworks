package store

import (
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// CommunitySpecSource marks a read-only entry, independently of which
// source currently maintains the model's shared parent metadata.
const CommunitySpecSource = "community"

var (
	ErrCommunityConflict = marketstate.ErrConflict
	ErrCommunityReadOnly = errors.New("managed inference specs are read-only")
)

// CommunityCopy is the cluster-wide pointer for one plan on a trusted Hub.
// Ownership: platform.
type CommunityCopy struct {
	CopyID                string `gorm:"primaryKey"`
	HubID                 string
	PlanID                string
	PublisherID           string
	PublisherKind         string
	TemplateID            uint
	CurrentLocalReleaseID *uint
	Revision              int64
}

// CommunityRelease retains the original signed manifest (including the risk
// references) and the digest of the received artifact in the local package store.
// Ownership: platform.
type CommunityRelease struct {
	ID               uint `gorm:"primaryKey"`
	CopyID           string
	ReleaseID        string
	Version          string
	TemplateID       uint
	OriginalSpecName string
	LocalSpecName    string
	ReceivedFileSHA  string
	ManifestSHA      string
	PackageDigest    string
	Manifest         []byte
	OfficialProof    []byte
	CreatedAt        time.Time
}

// CommunitySync stores the verified signed document for each independent stream.
// Ownership: platform.
type CommunitySync struct {
	HubID       string `gorm:"primaryKey"`
	Stream      string `gorm:"primaryKey"`
	Revision    int64
	Digest      string
	SignedBytes []byte
	VerifiedAt  time.Time
	ExpiresAt   time.Time
}

func (CommunitySync) TableName() string { return "community_sync" }

// VerifiedCommunitySpec is internal input from the verifier. It is never
// decoded directly from a user request. The native model has exactly one spec.
type VerifiedCommunitySpec struct {
	HubID, PlanID, ReleaseID, Version           string
	PublisherID, PublisherKind                  string
	ReceivedFileSHA, ManifestSHA, PackageDigest string
	Manifest, OfficialProof                     []byte
	Model                                       InferenceModel
	ExpectedRevision                            int64
	DeploymentOnly                              bool
}

// StoreCommunitySpec persists an already verified spec. The import use case
// can call storeCommunitySpec inside its ticket-consumption transaction.
func (s *Store) StoreCommunitySpec(input VerifiedCommunitySpec) (CommunityRelease, bool, error) {
	var release CommunityRelease
	var reused bool
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		release, reused, err = storeCommunitySpec(tx, input)
		return err
	})
	if err != nil {
		return CommunityRelease{}, false, err
	}
	if !reused {
		s.Bus.PublishChange(InferenceTemplateTopic, fmt.Sprint(release.TemplateID), "")
	}
	return release, reused, nil
}

func storeCommunitySpec(tx *gorm.DB, in VerifiedCommunitySpec) (CommunityRelease, bool, error) {
	var out CommunityRelease
	model := in.Model
	normalizeInferenceModel(&model)
	if model.ModelID == "" || len(model.Specs) != 1 || len(in.Manifest) == 0 ||
		(in.PublisherKind == "official") != (len(in.OfficialProof) > 0) {
		return out, false, errors.New("expected one verified community spec with matching provenance")
	}
	for _, value := range []string{in.HubID, in.PlanID, in.ReleaseID, in.Version, in.PublisherID,
		in.ReceivedFileSHA, in.ManifestSHA} {
		if strings.TrimSpace(value) == "" {
			return out, false, errors.New("incomplete community release")
		}
	}
	if err := rememberDigests(tx, in.HubID, []CommunityReleaseDigest{{in.HubID, in.ReleaseID, in.ManifestSHA}}); err != nil {
		return out, false, err
	}
	spec := model.Specs[0]
	normalizeInferenceSpec(&spec)
	// Bare flat YAML has no native package. Its received byte digest and
	// signed manifest are still mandatory, as for an attachment archive.
	if strings.TrimSpace(in.PackageDigest) == "" {
		switch strings.TrimSpace(spec.Assets) {
		case "", "[]", "null":
		default:
			return out, false, errors.New("missing community asset package digest")
		}
	}
	if spec.Name == "" || spec.Engine == "" || spec.Quantization == "" || spec.Image == "" {
		return out, false, errors.New("incomplete community spec")
	}
	if err := validateCatalogJSON(&spec); err != nil {
		return out, false, err
	}

	// Never save the incoming association or overwrite existing shared metadata.
	model.Specs = nil
	model.ID, model.Source, model.PackageDigest = 0, CommunitySpecSource, ""
	model.ReadmeEN, model.ReadmeZHCN = "", ""
	var parent InferenceModel
	err := tx.Where("model_id = ?", model.ModelID).First(&parent).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		parent = model
		err = tx.Create(&parent).Error
	}
	if err != nil {
		return out, false, err
	}

	if err = (CatalogOwner{}).check(tx, parent.ID); err != nil {
		return out, false, err
	}

	var copyRow CommunityCopy
	err = tx.Where("hub_id = ? AND plan_id = ?", in.HubID, in.PlanID).First(&copyRow).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		copyRow = CommunityCopy{CopyID: rand.Text(), HubID: in.HubID, PlanID: in.PlanID,
			TemplateID: parent.ID, PublisherID: in.PublisherID, PublisherKind: in.PublisherKind}
		err = tx.Create(&copyRow).Error
	}
	if err != nil {
		return out, false, err
	}
	// A retained historical release has no visible pointer. A fresh import
	// may reactivate it without resetting the monotonic revision.
	if copyRow.CurrentLocalReleaseID == nil && in.ExpectedRevision == 0 {
		in.ExpectedRevision = copyRow.Revision
	}
	if copyRow.PublisherID != in.PublisherID || copyRow.PublisherKind != in.PublisherKind ||
		copyRow.TemplateID != parent.ID || copyRow.Revision != in.ExpectedRevision {
		return out, false, ErrCommunityConflict
	}

	err = tx.Where("copy_id = ? AND release_id = ?", copyRow.CopyID, in.ReleaseID).First(&out).Error
	switch {
	case err == nil:
		// Repacking offline may change the received file hash. Never replace
		// the stored bytes or redirect a live deployment to the new file.
		if out.ManifestSHA != in.ManifestSHA || out.Version != in.Version || out.OriginalSpecName != spec.Name {
			return out, false, ErrCommunityConflict
		}
		if copyRow.CurrentLocalReleaseID != nil && *copyRow.CurrentLocalReleaseID == out.ID {
			return out, true, nil
		}
	case errors.Is(err, gorm.ErrRecordNotFound):
		out = CommunityRelease{CopyID: copyRow.CopyID, ReleaseID: in.ReleaseID, Version: in.Version,
			TemplateID: parent.ID, OriginalSpecName: spec.Name, LocalSpecName: "gwc-" + strings.ToLower(rand.Text()),
			ReceivedFileSHA: in.ReceivedFileSHA, ManifestSHA: in.ManifestSHA, PackageDigest: in.PackageDigest,
			Manifest: in.Manifest, OfficialProof: in.OfficialProof}
		spec.ID, spec.ModelID, spec.Source, spec.Name = 0, parent.ID, CommunitySpecSource, out.LocalSpecName
		spec.CatalogChannel, spec.CatalogVersion, spec.PackageDigest = "", "", in.PackageDigest
		if err := tx.Create(&spec).Error; err != nil {
			return out, false, err
		}
		if err := tx.Create(&out).Error; err != nil {
			return out, false, err
		}
	default:
		return out, false, err
	}
	if err := writeCoreMarker(tx, communityCatalogMarker, 1); err != nil {
		return out, false, err
	}
	// Staging shares immutable, verified storage with historical releases.
	// Only an explicit import can publish a pointer or advance its revision.
	if in.DeploymentOnly {
		return out, false, nil
	}
	result := tx.Model(&CommunityCopy{}).Where("copy_id = ? AND revision = ?", copyRow.CopyID, copyRow.Revision).
		Updates(CommunityCopy{CurrentLocalReleaseID: &out.ID, Revision: copyRow.Revision + 1})
	if result.Error != nil {
		return out, false, result.Error
	}
	if result.RowsAffected != 1 {
		return out, false, ErrCommunityConflict
	}
	return out, false, nil
}
