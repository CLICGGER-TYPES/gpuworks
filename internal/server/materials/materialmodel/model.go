// Package materialmodel defines pure value projections, sentinel errors,
// membership grant types, and answer classification policies shared between
// the store's material repository adapter and internal/server/materials.
// It never imports internal/server/store.
package materialmodel

import (
	"fmt"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ClusterMembershipGrantTimeout bounds a single live cluster membership grant.
const ClusterMembershipGrantTimeout = 5 * time.Second

// MaintenanceServing is the replicated maintenance phase in which business and
// material operations are served.
const MaintenanceServing = "serving"

// ClusterIdentity is the projection of the singleton cluster identity row.
type ClusterIdentity struct {
	ID            uint
	ClusterID     string
	CAFingerprint string
	Protocol      uint
	CreatedAt     time.Time
}

// ClusterAdmission is the projection of an admitted member row.
type ClusterAdmission struct {
	KeyFingerprint        string
	InvitationHash        string
	Address               string
	EnrollmentOrigin      string
	AdmittedAt            time.Time
	RevokedAt             *time.Time
	MaterialGrantSequence int64
	MemberID              int64
}

// ClusterTransportMember describes one bound, authorized cluster member.
type ClusterTransportMember struct {
	ID               uint64
	Address          string
	Role             string
	KeyFingerprint   string
	EnrollmentOrigin string
}

// ClusterMembershipGrant separates the members authorized to hold or answer
// for cluster operations from the complete Raft configuration that forms the
// material-majority denominator (ADR 0137 decisions 19 & 21).
type ClusterMembershipGrant struct {
	authorized []ClusterTransportMember
	counted    []cluster.Member
}

// NewClusterMembershipGrant constructs a ClusterMembershipGrant from an
// authorized bound member list and the complete live Raft configuration.
func NewClusterMembershipGrant(authorized []ClusterTransportMember, counted []cluster.Member) ClusterMembershipGrant {
	return ClusterMembershipGrant{
		authorized: slices.Clone(authorized),
		counted:    slices.Clone(counted),
	}
}

// Authorized returns the bound active members whose keys are authorized.
func (g ClusterMembershipGrant) Authorized() []ClusterTransportMember {
	return slices.Clone(g.authorized)
}

// Counted returns the entire live Raft configuration observed at grant time,
// including unbound members and revoked-admission members still in Raft.
func (g ClusterMembershipGrant) Counted() []cluster.Member {
	return slices.Clone(g.counted)
}

// Equal reports whether two grants observed the same authorized members and
// the same live Raft configuration (including roles).
func (g ClusterMembershipGrant) Equal(other ClusterMembershipGrant) bool {
	return slices.Equal(g.authorized, other.authorized) && slices.Equal(g.counted, other.counted)
}

// MaterialCountingGate applies the Decision 21 counting gate before a member
// decides whether peer replication or verification is needed.
//   - singleMember=true, err=nil when Counted() has fewer than 2 members
//     (single-member cluster: preserve single-member behavior).
//   - err=*MaterialPeersUnboundError when Counted() has >= 2 members yet
//     Authorized() has < 2 (no peers are bound — never treat as single-member).
//   - singleMember=false, err=nil when peers exist and at least one peer is bound.
func (g ClusterMembershipGrant) MaterialCountingGate() (singleMember bool, err error) {
	if len(g.counted) < 2 {
		return true, nil
	}
	if len(g.authorized) < 2 {
		return false, &MaterialPeersUnboundError{
			Configured: len(g.counted),
			Bound:      len(g.authorized),
		}
	}
	return false, nil
}

// MaterialPeersUnboundError is returned by the material counting gates when
// Counted() has other members beside self, yet Authorized() has only self
// (so none of the peers are bound — ADR 0137 decision 21).
type MaterialPeersUnboundError struct {
	Configured int
	Bound      int
}

func (e *MaterialPeersUnboundError) Error() string {
	return fmt.Sprintf("material peers unbound: %d configured members, only %d bound", e.Configured, e.Bound)
}

// ProductError returns the structured product error MATERIAL_PEERS_UNBOUND.
func (e *MaterialPeersUnboundError) ProductError() *messages.ProductError {
	return messages.NewProductError(messages.ErrorMaterialPeersUnbound, e.Error(), map[string]any{
		"configured": e.Configured,
		"bound":      e.Bound,
	})
}

// MaterialMajority returns the authorized peers to ask and the number of
// peer confirmations required for a material majority (ADR 0137 decision 21).
//
// The denominator always comes from grant.Counted() (the full Raft
// configuration). Only members in grant.Authorized() are returned as peers
// eligible to hold or answer:
//   - When V >= 3 (voters in Counted()), only voters count: a voter self needs
//     V/2 other voters; a non-voter self needs V/2+1 voters (self does not
//     count).
//   - When V < 3, all members in Counted() count (N/2, never 0).
func MaterialMajority(grant ClusterMembershipGrant, self uint64) (peers []ClusterTransportMember, required int) {
	counted := grant.counted
	voters := 0
	selfIsVoter := false
	for _, m := range counted {
		if m.Role == "voter" {
			voters++
			if m.ID == self {
				selfIsVoter = true
			}
		}
	}
	if voters >= 3 {
		peers = make([]ClusterTransportMember, 0, len(grant.authorized))
		for _, m := range grant.authorized {
			if m.ID != self && m.Role == "voter" {
				peers = append(peers, m)
			}
		}
		if selfIsVoter {
			required = voters / 2
		} else {
			required = voters/2 + 1
		}
		return peers, required
	}
	peers = make([]ClusterTransportMember, 0, len(grant.authorized))
	for _, m := range grant.authorized {
		if m.ID != self {
			peers = append(peers, m)
		}
	}
	required = len(counted) / 2
	if required < 1 {
		required = 1
	}
	return peers, required
}

// ClusterSessionPeer is one peer noted on this process's cluster session route.
type ClusterSessionPeer struct {
	ID      uint64
	Address string
}

// ClusterSessionRoute is the cluster membership identity observed at database open.
type ClusterSessionRoute struct {
	ID     uint64
	Key    []byte
	Secure bool
	Listen string
	Peers  []ClusterSessionPeer
}

// ClusterMaterialReader is an admitted key's standing to read a member's
// bytes on the holder routes (ADR 0148 decision 1).
type ClusterMaterialReader struct {
	Admission    ClusterAdmission
	JoinWindow   time.Duration
	Publications []MaterialManifestRecord
}

// MaintenancePhaseState is the durable maintenance phase observed at one revision.
type MaintenancePhaseState struct {
	Phase    string
	Revision int64
}

// MaterialManifestRecord identifies an immutable path-to-digest inventory.
type MaterialManifestRecord struct {
	SourceMemberID int64
	ClusterID      string
	SourceKey      string
	Digest         string
	Bytes          int64
	RecordedAt     time.Time
}

// MaterialReplica is one member's durable copy of a required file digest.
type MaterialReplica struct {
	Digest     string
	MemberID   int64
	Path       string
	RecordedAt time.Time
}

// MaterialRemoteReceipt records the receiver's authenticated acknowledgement
// for a content-addressed file on another member.
type MaterialRemoteReceipt struct {
	Digest     string
	MemberID   int64
	Bytes      int64
	RecordedAt time.Time
}

// MaterialHolder is one member that may hold the bytes of one digest.
type MaterialHolder struct {
	Digest   string
	MemberID uint64
}

// BatchFileDigest names the bytes of one batch file by content.
type BatchFileDigest struct {
	ID     string
	SHA256 string
	Bytes  int64
}

// CatalogPackageReferences is every catalog package a cluster member must hold,
// read from one bounded database snapshot, plus rows whose reference could not
// be read.
type CatalogPackageReferences struct {
	Digests    []string
	Unreadable []CatalogPackageReferenceRow
}

// CatalogPackageReferenceRow names one row by its kind and id.
type CatalogPackageReferenceRow struct {
	Kind string
	ID   uint
}

// CatalogPackageSource identifies one of the four replicated tables that hold
// catalog package references.
type CatalogPackageSource int

const (
	CatalogSourceInferenceModel CatalogPackageSource = iota
	CatalogSourceInferenceSpec
	CatalogSourceDeployment
	CatalogSourceInstance
	CatalogSourceCount
)

// Kind returns the stable human-facing table kind used in row faults.
func (s CatalogPackageSource) Kind() string {
	switch s {
	case CatalogSourceInferenceModel:
		return "inference model"
	case CatalogSourceInferenceSpec:
		return "inference spec"
	case CatalogSourceDeployment:
		return "deployment"
	case CatalogSourceInstance:
		return "instance"
	default:
		return ""
	}
}

// MaterialTableWatermark records the highest primary key and stored update
// timestamp observed for one replicated table's material rows.
type MaterialTableWatermark struct {
	MaxID        uint
	MaxUpdatedAt string
	MaxUpdatedID uint
}

// Zero reports whether no row has been observed for this table yet.
func (w MaterialTableWatermark) Zero() bool {
	return w.MaxID == 0 && w.MaxUpdatedAt == "" && w.MaxUpdatedID == 0
}

// Observe advances the watermark with one observed row's id and updated timestamp.
func (w *MaterialTableWatermark) Observe(id uint, updatedAt string) {
	if id > w.MaxID {
		w.MaxID = id
	}
	if updatedAt > w.MaxUpdatedAt || (updatedAt == w.MaxUpdatedAt && id > w.MaxUpdatedID) {
		w.MaxUpdatedAt = updatedAt
		w.MaxUpdatedID = id
	}
}

// MaterialBatchWatermark records the highest SQLite rowid and anchor row
// identity observed for batch_files or batch_result_segments.
type MaterialBatchWatermark struct {
	MaxRowID        int64
	AnchorID        string
	AnchorBatchID   string
	AnchorSeq       int
	AnchorSHA256    string
	TotalCount      int64
	ZeroDigestCount int64
}

// CatalogOriginalRow is one file received from a marketplace publisher: its
// digest as stored ("sha256:" and lowercase hex) and one release naming it.
type CatalogOriginalRow struct {
	ID              uint
	ReceivedFileSHA string
}

// MaterialTableCounts holds the live row counts of each material table's
// reference rows, read through indexes without scanning table pages.
type MaterialTableCounts struct {
	Images              int64
	CatalogPackages     [CatalogSourceCount]int64
	Details             int64
	Logos               int64
	Tokenizers          int64
	BatchFiles          int64
	BatchFilesTotal     int64
	BatchResultSegments int64
}

// BatchFilesWithoutDigest returns the number of batch_files rows whose digest
// is still empty.
func (c MaterialTableCounts) BatchFilesWithoutDigest() int64 {
	if c.BatchFilesTotal <= c.BatchFiles {
		return 0
	}
	return c.BatchFilesTotal - c.BatchFiles
}

// MaterialImageRow is one image row read for material derivation.
type MaterialImageRow struct {
	ID                uint
	OfflineBlobPath   string
	OfflineBlobSHA256 string
	OfflineBlobBytes  int64
	UpdatedText       string
}

// MaterialCatalogPackageRow is one parsed catalog package reference row.
type MaterialCatalogPackageRow struct {
	ID          uint
	Kind        string
	Digests     []string
	Unreadable  bool
	UpdatedText string
}

// MaterialBenchmarkPointRow is one benchmark detail row read for material derivation.
type MaterialBenchmarkPointRow struct {
	ID          uint
	RunID       uint
	Seq         int
	DetailPath  string
	UpdatedText string
}

// ModelLogoRow is one model logo row read for material derivation.
type ModelLogoRow struct {
	ID          uint
	LogoPath    string
	UpdatedText string
}

// MaterialBenchmarkRunRow is one benchmark tokenizer row read for material derivation.
type MaterialBenchmarkRunRow struct {
	ID           uint
	LoadOrigin   string
	TokenizerRef string
	UpdatedText  string
}

// MaterialBatchFileRow is one batch file digest row read for material derivation.
type MaterialBatchFileRow struct {
	RowID  int64
	ID     string
	SHA256 string
	Bytes  int64
}

// MaterialBatchResultSegmentRow is one replicated partial-result segment row
// read for material derivation.
type MaterialBatchResultSegmentRow struct {
	RowID   int64
	BatchID string
	Seq     int
	SHA256  string
	Bytes   int64
}

// ImageRow is the offline-blob projection of an image row.
type ImageRow struct {
	ID                uint
	OfflineBlobPath   string
	OfflineBlobSHA256 string
	OfflineBlobBytes  int64
}

// BenchmarkRunRow is the tokenizer projection of a benchmark run row.
type BenchmarkRunRow struct {
	ID           uint
	LoadOrigin   string
	TokenizerRef string
}

// BenchmarkPointRow is the detail-path projection of a benchmark point row.
type BenchmarkPointRow struct {
	ID         uint
	RunID      uint
	Seq        int
	DetailPath string
}

// ModelRow is the logo-path projection of a model row.
type ModelRow struct {
	ID       uint
	LogoPath string
}

// BatchResultSegmentRow is the projection of a batch result segment row.
type BatchResultSegmentRow struct {
	BatchID string
	Seq     int
	SHA256  string
	Bytes   int64
}

// StoragePolicy holds the platform-wide storage settings.
type StoragePolicy struct {
	ReserveFreeBytes int64 `json:"reserve_free_bytes"`
}

// DefaultReserveFreeBytes is the reserve when the policy does not set one.
func DefaultReserveFreeBytes(diskTotal int64) int64 {
	const cap = 50 << 30
	tenth := diskTotal / 10
	if tenth > 0 && tenth < cap {
		return tenth
	}
	return cap
}

// ModelLogoDigest answers the SHA-256 a content-named logo file carries in
// its name (<64 hex digits>.png, .jpg, .gif or .webp), false for any other name.
func ModelLogoDigest(name string) (string, bool) {
	if len(name) != 68 && len(name) != 69 {
		return "", false
	}
	ext := name[64:]
	if ext != ".png" && ext != ".jpg" && ext != ".gif" && ext != ".webp" {
		return "", false
	}
	for _, c := range name[:64] {
		if c < '0' || c > '9' && c < 'a' || c > 'f' {
			return "", false
		}
	}
	return name[:64], true
}

// AdmissionCloseCause names why a member's business admission was closed.
type AdmissionCloseCause string

const (
	CloseProofCanceled    AdmissionCloseCause = "proof_canceled"
	CloseProofExpired     AdmissionCloseCause = "proof_expired"
	CloseProofRunCanceled AdmissionCloseCause = "proof_run_canceled"
	CloseProofContextEnd  AdmissionCloseCause = "proof_context_ended"
	CloseProofFailed      AdmissionCloseCause = "proof_failed"

	CloseProofStopped     AdmissionCloseCause = "proof_stopped"
	CloseMemberStopping   AdmissionCloseCause = "member_stopping"
	CloseTransportRefused AdmissionCloseCause = "transport_refresh_refused"
	CloseOwnOriginChanged AdmissionCloseCause = "own_origin_changed"
	CloseMemberAbsent     AdmissionCloseCause = "member_absent"
	CloseMaterialProbe    AdmissionCloseCause = "material_probe_rejected"
	CloseMaterialStartup  AdmissionCloseCause = "material_startup_rejected"
	CloseMaterialCheck    AdmissionCloseCause = "material_check_rejected"
	CloseMaterialPass     AdmissionCloseCause = "material_pass_rejected"
	CloseOriginRegistered AdmissionCloseCause = "origin_registered"
	CloseWriterRefused    AdmissionCloseCause = "writer_refused"
	CloseOther            AdmissionCloseCause = "other"
)

// Refusal codes shared between material eligibility and business admission:
// the wire values of internal/proto, which the refusal header and the coded
// answer carry.
const (
	RefusalDataSuperseded   = proto.RefusalDataSuperseded
	RefusalIdentityConflict = proto.RefusalIdentityConflict
	RefusalMemberRevoked    = proto.RefusalMemberRevoked
)
