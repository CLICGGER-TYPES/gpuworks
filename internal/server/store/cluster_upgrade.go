package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// A cluster changes its schema in one coordinated step. Members are first
// replaced by an executable that has migrations the database has not applied
// (wherever they sit in its list, migration_markers.go); such a member serves
// the database and keeps its business closed.
// When every member has reported that executable, the leader takes the
// maintenance phase to upgrading, applies the migrations once, and returns the
// phase to serving. The phase closes business writes on every member for the
// whole step, including a member that still runs the earlier executable.
//
// Nothing here stores a target: the target is the migration list of the
// executable that performs a step, and every step requires every member to
// have reported that same list. A step interrupted by a leadership change is
// repeated on the new leader; applied migrations are skipped by their markers.

var (
	// ErrSchemaUpgradePending means the database has applied some of this
	// executable's migrations and nothing else. The member waits for the
	// cluster upgrade.
	ErrSchemaUpgradePending = errors.New("database schema is older than this executable and awaits the cluster upgrade")
	// ErrClusterUpgradeRefused means a step's precondition does not hold.
	// Nothing was changed.
	ErrClusterUpgradeRefused = errors.New("cluster upgrade step refused")
)

// clusterUpgradeReportFresh is how recently a member must have repeated its
// report to count as present. A waiting member repeats it every second.
const clusterUpgradeReportFresh = 30 * time.Second

const (
	// One row per member, keyed by a prefix of its key fingerprint that keeps
	// the key within the settings key length.
	clusterUpgradeMemberSetting = "cluster.upgrade.member:"
	// The schema position at which the window began; abort returns only there.
	clusterUpgradeBaseSetting = "cluster.upgrade.base"
)

// isClusterUpgradeSetting identifies the rows a cluster upgrade keeps in the
// settings table. They are not platform settings and are removed at its end.
func isClusterUpgradeSetting(key SettingKey) bool {
	return strings.HasPrefix(string(key), "cluster.upgrade.")
}

// schemaPosition is a schema: for the core list the number of markers, the
// name of the highest and the digest of them all (markersDigest), and the
// same for every extension namespace that has a marker. The digest tells
// apart two sets with the same count and highest marker, such as a database
// without 265 and an executable whose 264 is another migration.
//
// The value is written as JSON into the upgrade's settings rows (a member's
// report and the base). A row written before the digest has none: such a
// report never equals a position that has one, so a member that reported
// from an executable without the digest is asked to report again, and a base
// without one is compared by count and highest marker (sameAsBase).
type schemaPosition struct {
	Markers int                       `json:"markers"`
	Last    string                    `json:"last"`
	Digest  string                    `json:"digest,omitempty"`
	Sets    map[string]schemaPosition `json:"sets,omitempty"`
}

func (p schemaPosition) equal(other schemaPosition) bool {
	return p.matches(other, true)
}

// sameAsBase reports whether the applied position p is still the base the
// window began at; a base recorded without a digest is compared without it.
func (p schemaPosition) sameAsBase(base schemaPosition) bool {
	return p.matches(base, base.Digest != "")
}

func (p schemaPosition) matches(other schemaPosition, digest bool) bool {
	if p.Markers != other.Markers || p.Last != other.Last || len(p.Sets) != len(other.Sets) {
		return false
	}
	if digest && p.Digest != other.Digest {
		return false
	}
	for namespace, set := range p.Sets {
		if theirs, ok := other.Sets[namespace]; !ok || !set.matches(theirs, digest) {
			return false
		}
	}
	return true
}

// extensionMarkers counts the markers of every namespace.
func (p schemaPosition) extensionMarkers() int {
	total := 0
	for _, set := range p.Sets {
		total += set.Markers
	}
	return total
}

func positionOf(list []migration, sets []MigrationSet) schemaPosition {
	position := markersPosition(listMarkers(list))
	for _, set := range sets {
		if len(set.Migrations) > 0 {
			if position.Sets == nil {
				position.Sets = map[string]schemaPosition{}
			}
			position.Sets[set.Namespace] = markersPosition(setMarkers(set))
		}
	}
	return position
}

// clusterUpgrader performs the upgrade steps for one executable's schema:
// the core migration list and the migration sets of its extension modules.
type clusterUpgrader struct {
	s                *Store
	list             []migration
	sets             []MigrationSet
	postMigrate      func(context.Context, *Store) error
	postMigrateCheck func(context.Context, *Store) error
}

func (s *Store) clusterUpgrader() clusterUpgrader {
	return clusterUpgrader{s: s, list: coreMigrations(false), sets: s.extensions}
}

// ClusterUpgradeFor is the Store's upgrade steps for an executable that
// includes these extension migration sets. A Store bound before its
// extension schemas were adopted does not know them otherwise.
func (s *Store) ClusterUpgradeFor(sets []MigrationSet) ClusterUpgradeSteps {
	return ClusterUpgradeSteps{u: clusterUpgrader{s: s, list: coreMigrations(false), sets: sets}}
}

// ClusterUpgradeSteps are the upgrade steps bound to one executable's schema.
type ClusterUpgradeSteps struct{ u clusterUpgrader }

// WithPostMigrate attaches an idempotent data step that runs on the database
// leader inside the upgrading maintenance window right after schema migrations
// succeed, and a read-only check that Finish verifies before reopening serving
// (ADR 0151 decision 6).
func (c ClusterUpgradeSteps) WithPostMigrate(apply, check func(context.Context, *Store) error) ClusterUpgradeSteps {
	c.u.postMigrate = apply
	c.u.postMigrateCheck = check
	return c
}

func (c ClusterUpgradeSteps) Status(ctx context.Context) (ClusterUpgradeStatus, error) {
	return c.u.status(ctx)
}
func (c ClusterUpgradeSteps) Report(ctx context.Context, memberKey string) error {
	return c.u.report(ctx, memberKey)
}
func (c ClusterUpgradeSteps) Begin(ctx context.Context) (ClusterUpgradeStatus, error) {
	return c.u.begin(ctx)
}
func (c ClusterUpgradeSteps) Migrate(ctx context.Context) (ClusterUpgradeStatus, error) {
	return c.u.migrate(ctx)
}
func (c ClusterUpgradeSteps) Finish(ctx context.Context) (ClusterUpgradeStatus, error) {
	return c.u.finish(ctx)
}
func (c ClusterUpgradeSteps) Abort(ctx context.Context) (ClusterUpgradeStatus, error) {
	return c.u.abort(ctx)
}

func pendingSchemaMigrations(db *gorm.DB) (int, error) {
	return pendingMigrationsOf(db, coreMigrations(false))
}

// pendingMigrationsOf counts list's migrations the database has not applied.
// Every marker must name one of list's migrations; the missing ones may sit
// anywhere in list (GWKS-940).
func pendingMigrationsOf(db *gorm.DB, list []migration) (int, error) {
	pending, _, err := appliedMarkersOf(db, list)
	return pending, err
}

// appliedMarkersOf is pendingMigrationsOf that also returns the markers.
func appliedMarkersOf(db *gorm.DB, list []migration) (int, []markerKey, error) {
	var applied []SchemaMigration
	if err := db.Select("version", "name").Order("version").Limit(len(list) + 1).Find(&applied).Error; err != nil {
		return 0, nil, fmt.Errorf("%w: read migration markers: %w", ErrSchemaIncompatible, err)
	}
	if len(applied) == 0 || len(applied) > len(list) {
		return 0, nil, fmt.Errorf("%w: this executable knows %d migration markers, the database has %d", ErrSchemaIncompatible, len(list), len(applied))
	}
	keys := make([]markerKey, len(applied))
	for i, marker := range applied {
		keys[i] = markerKey{marker.Version, marker.Name}
	}
	pending, err := missingMarkers(keys, listMarkers(list))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrSchemaIncompatible, err)
	}
	return pending, keys, nil
}

func clusterUpgradeMemberKey(fingerprint string) (string, error) {
	if !validClusterDigest(fingerprint, 32) {
		return "", ErrClusterAdmissionRejected
	}
	return clusterUpgradeMemberSetting + fingerprint[:40], nil
}

// ReportClusterUpgradeCapability records which migration list the member with
// this key runs. A member reports each time it finds the schema behind its
// executable, so a report always comes from an executable that waits.
func (s *Store) ReportClusterUpgradeCapability(ctx context.Context, memberKey string) error {
	return s.clusterUpgrader().report(ctx, memberKey)
}

func (u clusterUpgrader) report(ctx context.Context, memberKey string) error {
	s := u.s
	key, err := clusterUpgradeMemberKey(memberKey)
	if err != nil {
		return err
	}
	value, err := json.Marshal(positionOf(u.list, u.sets))
	if err != nil {
		return err
	}
	// The time is the database's, so every member's report is dated by one
	// clock. A repeated report is rewritten only once its date is half the
	// freshness bound old.
	return s.db.WithContext(ctx).Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP
		WHERE settings.value != excluded.value OR COALESCE(strftime('%s', 'now') - strftime('%s', settings.updated_at), ?) >= ?`,
		key, string(value), int(clusterUpgradeReportFresh/time.Second), int(clusterUpgradeReportFresh/time.Second)/2).Error
}

// refuseNotReady says which members keep a step from running.
func refuseNotReady(status ClusterUpgradeStatus) error {
	var differ, silent []string
	for _, member := range status.Members {
		switch {
		case !member.Reported || !member.position.equal(status.want):
			differ = append(differ, member.Address)
		case !member.Fresh:
			silent = append(silent, member.Address)
		}
	}
	if len(differ) > 0 {
		return refuseClusterUpgrade("these members have not reported this executable's migrations (%d core, %d of extension modules): %s",
			status.Known, status.KnownExtensions, strings.Join(differ, ", "))
	}
	return refuseClusterUpgrade("fewer than half of the members repeated their report in the last %s; silent: %s", clusterUpgradeReportFresh, strings.Join(silent, ", "))
}

func refuseClusterUpgrade(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrClusterUpgradeRefused, fmt.Sprintf(format, args...))
}

// BeginClusterUpgrade closes business on every member by taking the phase
// from serving to upgrading. It requires migrations to apply and every member
// reporting this executable. It continues a begin that stopped part way, and
// is confined to the database leader.
func (s *Store) BeginClusterUpgrade(ctx context.Context) (ClusterUpgradeStatus, error) {
	return s.clusterUpgrader().begin(ctx)
}

func (u clusterUpgrader) begin(ctx context.Context) (ClusterUpgradeStatus, error) {
	s := u.s
	status, err := u.status(ctx)
	if err != nil {
		return status, err
	}
	if status.Phase.Phase == MaintenanceUpgrading {
		return status, nil
	}
	if status.Phase.Phase == MaintenanceRecovering {
		return status, refuseClusterUpgrade("an earlier upgrade is finishing (phase recovering); finish it first")
	}
	if status.Pending() == 0 {
		return status, refuseClusterUpgrade("the database already has every migration of this executable; no window is needed")
	}
	if !status.Ready() {
		return status, refuseNotReady(status)
	}
	if status.Phase.Phase == MaintenanceServing {
		value, err := json.Marshal(status.applied)
		if err != nil {
			return status, err
		}
		if err := s.schedulingWriter().WithContext(ctx).Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			clusterUpgradeBaseSetting, string(value), time.Now().UTC()).Error; err != nil {
			return status, err
		}
		status.Base, status.base = status.Applied, status.applied
	}
	isolated := make([]string, 0, len(status.Members))
	for _, member := range status.Members {
		isolated = append(isolated, member.KeyFingerprint)
	}
	for status.Phase.Phase != MaintenanceUpgrading {
		switch status.Phase.Phase {
		case MaintenanceServing:
			status.Phase, err = s.TransitionMaintenancePhase(ctx, status.Phase, MaintenanceFreezing)
		case MaintenanceFreezing:
			status.Phase, err = s.TransitionMaintenancePhase(ctx, status.Phase, MaintenanceFrozen)
		case MaintenanceFrozen:
			// Every member reported an executable that waits with its
			// business closed, which is what isolates it.
			status.Phase, err = s.EstablishSafeMaintenancePoint(ctx, status.Phase, isolated)
		case MaintenanceDrained:
			status.Phase, err = s.TransitionMaintenancePhase(ctx, status.Phase, MaintenanceUpgrading)
		default:
			err = ErrMaintenanceTransitionInvalid
		}
		if err != nil {
			return status, err
		}
	}
	return status, nil
}

// MigrateClusterSchema applies this executable's pending migrations once, on
// the database leader, while the phase is upgrading. Each migration commits
// with its marker, so a repeated call after an interruption applies only what
// is left.
func (s *Store) MigrateClusterSchema(ctx context.Context) (ClusterUpgradeStatus, error) {
	return s.clusterUpgrader().migrate(ctx)
}

func (u clusterUpgrader) migrate(ctx context.Context) (ClusterUpgradeStatus, error) {
	s := u.s
	status, err := u.status(ctx)
	if err != nil {
		return status, err
	}
	if status.Phase.Phase != MaintenanceUpgrading {
		return status, refuseClusterUpgrade("migrations are applied only in phase upgrading, the phase is %s", status.Phase.Phase)
	}
	if !status.Ready() {
		return status, refuseNotReady(status)
	}
	db := s.schedulingWriter().WithContext(ctx)
	if err := migrateDB(db, u.list); err != nil {
		return status, err
	}
	// The extension modules' own schemas follow the core's, as they do when
	// a single server starts.
	if err := validateMigrationSets(u.sets); err != nil {
		return status, err
	}
	if err := migrateNamespaces(db, u.sets); err != nil {
		return status, err
	}
	if u.postMigrate != nil {
		if err := u.postMigrate(ctx, s); err != nil {
			return status, err
		}
	}
	return u.status(ctx)
}

// FinishClusterUpgrade returns the phase to serving once the database has
// every migration of this executable and every member reports it, and removes
// the upgrade's records. Members open business again on their own.
func (s *Store) FinishClusterUpgrade(ctx context.Context) (ClusterUpgradeStatus, error) {
	return s.clusterUpgrader().finish(ctx)
}

func (u clusterUpgrader) finish(ctx context.Context) (ClusterUpgradeStatus, error) {
	s := u.s
	status, err := u.status(ctx)
	if err != nil {
		return status, err
	}
	if status.Phase.Phase == MaintenanceServing {
		return status, nil
	}
	if status.Phase.Phase != MaintenanceUpgrading && status.Phase.Phase != MaintenanceRecovering {
		return status, refuseClusterUpgrade("the phase is %s; only an upgrade that reached upgrading is finished", status.Phase.Phase)
	}
	if status.Pending() != 0 {
		return status, refuseClusterUpgrade("%d migrations are not applied", status.Pending())
	}
	if !status.Ready() {
		return status, refuseNotReady(status)
	}
	if u.postMigrateCheck != nil {
		if err := u.postMigrateCheck(ctx, s); err != nil {
			return status, refuseClusterUpgrade("post-migration check did not pass; run migrate again: %v", err)
		}
	}
	return s.reopenAfterClusterUpgrade(ctx, status)
}

// AbortClusterUpgrade returns the phase to serving without a schema change.
// It is refused once a migration has been applied: the earlier executables
// could not serve that schema, so the way back is then a restored backup.
func (s *Store) AbortClusterUpgrade(ctx context.Context) (ClusterUpgradeStatus, error) {
	return s.clusterUpgrader().abort(ctx)
}

func (u clusterUpgrader) abort(ctx context.Context) (ClusterUpgradeStatus, error) {
	s := u.s
	status, err := u.status(ctx)
	if err != nil {
		return status, err
	}
	switch status.Phase.Phase {
	case MaintenanceServing:
		return status, nil
	case MaintenanceFreezing, MaintenanceFrozen, MaintenanceDrained:
		if status.Phase, err = s.TransitionMaintenancePhase(ctx, status.Phase, MaintenanceServing); err != nil {
			return status, err
		}
		return status, s.removeClusterUpgradeRecords(ctx)
	}
	if status.Base == 0 || !status.applied.sameAsBase(status.base) {
		return status, refuseClusterUpgrade("the schema has moved in this window (core markers %d, now %d; extension markers %d, now %d); restore a backup to go back",
			status.base.Markers, status.Applied, status.base.extensionMarkers(), status.AppliedExtensions)
	}
	return s.reopenAfterClusterUpgrade(ctx, status)
}

func (s *Store) reopenAfterClusterUpgrade(ctx context.Context, status ClusterUpgradeStatus) (ClusterUpgradeStatus, error) {
	var err error
	if status.Phase.Phase == MaintenanceUpgrading {
		if status.Phase, err = s.TransitionMaintenancePhase(ctx, status.Phase, MaintenanceRecovering); err != nil {
			return status, err
		}
	}
	if status.Phase, err = s.TransitionMaintenancePhase(ctx, status.Phase, MaintenanceServing); err != nil {
		return status, err
	}
	status.Base = 0
	return status, s.removeClusterUpgradeRecords(ctx)
}

func (s *Store) removeClusterUpgradeRecords(ctx context.Context) error {
	return s.schedulingWriter().WithContext(ctx).Exec(`DELETE FROM settings WHERE key = ? OR key LIKE ?`,
		clusterUpgradeBaseSetting, clusterUpgradeMemberSetting+"%").Error
}
