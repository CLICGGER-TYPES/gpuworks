package store

import (
	"fmt"
	"time"

	"gorm.io/gorm"
)

// Timeline reads for instance and deployment events: newest first, cursor
// paginated, and folded so a run of identical milestones reads as one entry.
//
// Folding happens on read rather than by rewriting history. Databases written
// before progress stopped being an event hold runs of tens of thousands of rows
// that differ only in a byte counter; deleting them would destroy history to
// fix a display problem, and migrating them would rewrite it. Retention ages
// them out on its own schedule, and until then the timeline stays readable.

// eventTimelineDefaultLimit and eventTimelineMaxLimit bound one page. The
// maximum matches the fixed limit the endpoint used to return in full, so a
// client that asks for everything gets no less than it used to.
const (
	eventTimelineDefaultLimit = 100
	eventTimelineMaxLimit     = 500
)

// eventFoldKey is what makes two adjacent rows the same milestone: the same
// instance, kind, code, state and phase. Everything else about a progress row -
// its message, its byte counters - is a sample of that milestone, not another
// one.
//
// Data is free text on rows written before events carried codes, and
// json_extract raises on malformed JSON, so such a row falls back to comparing
// the raw text. That keeps distinct historical entries distinct instead of
// silently collapsing them into one.
//
// An entry about the collection of an instance's log (EventKindLog) is never
// a sample of the one before it: the store writes at most one per instance
// in instanceLogFollowEntryEvery, and each is a break of its own with its
// own time. Its id keeps it apart.
const eventFoldKey = `COALESCE(instance_uuid,'') || char(31) || COALESCE(kind,'') || char(31) || COALESCE(code,'') || char(31) ||
	CASE WHEN kind = 'log' THEN id ELSE '' END || char(31) ||
	CASE WHEN json_valid(data)
		THEN COALESCE(json_extract(data,'$.state'),'') || char(31) || COALESCE(json_extract(data,'$.phase'),'')
		ELSE COALESCE(data,'')
	END`

// The window is computed over the whole scope, never over the page. A row is
// the end of its run if the next row by id is a different milestone, which is a
// property of the row itself - so it does not change as the cursor moves, and a
// run that straddles a page boundary can neither be returned twice nor lost.
//
// The scope is read newest first along the (instance_uuid, id) or
// (deployment_id, id) index, and the next row by id is the previous one in that
// order (LAG over id DESC). The outer query keeps that order rather than
// sorting again: an ORDER BY there would copy every row of the scope into a
// temporary b-tree before the first one could be returned. The tests pin both
// the order and the plan.
const eventTimelineQuery = `SELECT id, instance_id, instance_uuid, deployment_id, node_uuid, kind, code, message, data, created_at FROM (
	SELECT id, instance_id, instance_uuid, deployment_id, node_uuid, kind, code, message, data, created_at,
		` + eventFoldKey + ` AS fold_key,
		LAG(` + eventFoldKey + `) OVER (ORDER BY id DESC) AS next_fold_key
	FROM instance_events WHERE %s ORDER BY id DESC
)
WHERE (next_fold_key IS NULL OR next_fold_key <> fold_key) AND (? = 0 OR id < ?)
LIMIT ?`

// NormalizeEventTimelineLimit clamps a requested page size into the supported
// range. Zero selects the default.
func NormalizeEventTimelineLimit(limit int) int {
	if limit <= 0 {
		return eventTimelineDefaultLimit
	}
	if limit > eventTimelineMaxLimit {
		return eventTimelineMaxLimit
	}
	return limit
}

// InstanceTimeline returns one page of an instance's folded timeline in the
// tenant, newest first. before is an exclusive event id cursor; 0 starts at
// the newest entry.
//
// It is addressed by UUID, not by loading the instance first: the history
// outlives the instance row, and requiring the row to exist would hide
// exactly the events a deleted deployment is diagnosed from. So the events'
// deployment is found from the events themselves, joined to the tenant's
// deployments and deleted deployments: an instance of another tenant has no
// timeline here, and an event that names no deployment (a row from before
// events carried one, ADR 0099 decision 2) is the platform's, not the
// tenant's.
func (t *TenantStore) InstanceTimeline(uuid string, before uint, limit int) ([]InstanceEvent, error) {
	if uuid == "" {
		return nil, nil
	}
	ids, err := t.instanceEventDeployments(uuid)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	db := markParentIDs(t.reader(), "instance_events", "deployment_id IN ?", ids...)
	return eventTimeline(db, "instance_uuid = ? AND deployment_id IN ?", []any{uuid, ids}, before, limit)
}

// instanceEventDeployments are the deployments of the tenant, live or
// deleted, that an instance's events name: one, since an instance belongs
// to one deployment.
func (t *TenantStore) instanceEventDeployments(uuid string) ([]uint, error) {
	var ids []uint
	for _, parent := range []string{"deployments", "deleted_deployments"} {
		var found []uint
		err := t.eventsUnder(t.reader(), parent).Where("instance_events.instance_uuid = ?", uuid).
			Distinct().Pluck("instance_events.deployment_id", &found).Error
		if err != nil {
			return nil, err
		}
		ids = append(ids, found...)
	}
	return sortedUnique(ids), nil
}

// eventsUnder is db on instance_events joined to parent, deployments or
// deleted_deployments, limited to the parent rows of the tenant: the events
// of the tenant's deployments, live or deleted (ADR 0099 decision 2).
func (t *TenantStore) eventsUnder(db *gorm.DB, parent string) *gorm.DB {
	return db.Model(&InstanceEvent{}).Joins("JOIN "+parent+" ON "+parent+".id = instance_events.deployment_id").
		Where(parent+".tenant_id = ?", t.id)
}

// hasRecentLogFollowEntry reports whether the instance has an entry of code
// written within instanceLogFollowEntryEvery. It reads the instance's
// entries of that span only: the span is turned into an id range by the
// created_at index, and the instance's rows in it come from
// (instance_uuid, id) (TestRecentLogFollowEntryReadsTheInstancesRecentRowsOnTheReadHandle);
// the kind is kept off (kind, id), which would read every instance's log
// entries of the span. It reads on the read handle: a report that is
// dropped takes no turn on the single writer.
func (t *TenantStore) hasRecentLogFollowEntry(inst *Instance, code string) (bool, error) {
	since := time.Now().UTC().Add(-instanceLogFollowEntryEvery)
	ids, empty, err := t.s.historyIDRange(since, time.Time{})
	if err != nil || empty {
		return false, err
	}
	var recent []InstanceEvent
	err = t.eventsUnder(t.reader(), "deployments").Select("instance_events.id").
		Where("instance_events.instance_uuid = ? AND instance_events.id >= ? AND +instance_events.kind = ? AND instance_events.code = ? AND instance_events.created_at >= ?",
			inst.UUID, ids.from, EventKindLog, code, since).
		Limit(1).Find(&recent).Error
	return len(recent) > 0, err
}

// DeploymentTimeline returns one page of a deployment's folded timeline in
// the tenant, including entries recorded before any instance existed and
// those of a deployment since deleted. A deployment of another tenant has
// none.
func (t *TenantStore) DeploymentTimeline(deploymentID uint, before uint, limit int) ([]InstanceEvent, error) {
	return t.DeploymentTimelineIn(deploymentID, EventWindow{}, before, limit)
}

// EventWindow bounds a timeline read by the time each entry was written,
// both ends included; a zero end leaves that side open.
type EventWindow struct {
	Since, Until time.Time

	// resolved, ids and empty are the window turned into the ids its
	// entries can hold, once Store.ResolveEventWindow has looked them up;
	// a window that is not resolved is looked up by each read.
	resolved bool
	ids      eventIDRange
	empty    bool
}

func (w EventWindow) open() bool { return w.Since.IsZero() && w.Until.IsZero() }

// DeploymentTimelineIn is DeploymentTimeline cut to the entries written in
// window, so a view of a past time range reads what happened then rather
// than the newest page. The cursor pages within the window, and a run of
// identical milestones folds to the newest row the window holds: a run that
// goes on past the window's end still shows in it.
//
// The window is first turned into an id range through the created_at index
// (as the scheduling history does), so the read is a bounded range of the
// (deployment_id, id) index: a window long past costs the rows in it, not
// the deployment's whole history.
func (t *TenantStore) DeploymentTimelineIn(deploymentID uint, window EventWindow, before uint, limit int) ([]InstanceEvent, error) {
	if deploymentID == 0 {
		return nil, nil
	}
	ok, err := t.hasDeploymentHistory(deploymentID)
	if err != nil || !ok {
		return nil, err
	}
	scope, args, empty, err := t.s.deploymentTimelineScope(deploymentID, window)
	if err != nil || empty {
		return nil, err
	}
	db := markParentIDs(t.reader(), "instance_events", timelineDeploymentScope, deploymentID)
	return eventTimeline(db, scope, args, before, limit)
}

// ResolveEventWindow turns window into the ids its entries can hold, the
// lookup every windowed read otherwise makes for itself. The ids depend on
// the window alone, not on a deployment, so a request that reads many
// deployments' timelines in one window resolves it once and passes the
// result to each read. An open or already resolved window is returned as
// is.
func (s *Store) ResolveEventWindow(window EventWindow) (EventWindow, error) {
	if window.open() || window.resolved {
		return window, nil
	}
	ids, empty, err := s.historyIDRange(window.Since, window.Until)
	if err != nil {
		return EventWindow{}, err
	}
	window.resolved, window.ids, window.empty = true, ids, empty
	return window, nil
}

// deploymentTimelineScope is the predicate, and its arguments, of a
// deployment's timeline in window: the deployment alone for an open window,
// and otherwise also the id range the window's entries can hold and the
// times themselves. empty is a window no entry lies in.
func (s *Store) deploymentTimelineScope(deploymentID uint, window EventWindow) (scope string, args []any, empty bool, err error) {
	scope, args = timelineDeploymentScope, []any{deploymentID}
	if window.open() {
		return scope, args, false, nil
	}
	window, err = s.ResolveEventWindow(window)
	if err != nil || window.empty {
		return "", nil, window.empty, err
	}
	scope, args = windowedScope(scope, args, window.ids, window)
	return scope, args, false, nil
}

// timelineDeploymentScope is the predicate of a deployment's timeline; the
// window's bounds are joined to it with AND only, so it stays the condition
// the tenant guard binds.
const (
	timelineDeploymentScope = "deployment_id = ?"
	timelineFromID          = " AND id >= ?"
	timelineToID            = " AND id <= ?"
	timelineSince           = " AND created_at >= ?"
	timelineUntil           = " AND created_at <= ?"
)

// windowedScope adds the window's bounds to scope: the id range its entries
// can hold, which the index reads, and the times themselves, which decide
// which rows are in.
func windowedScope(scope string, args []any, ids eventIDRange, window EventWindow) (string, []any) {
	args = append([]any(nil), args...)
	if ids.from != 0 {
		scope, args = scope+timelineFromID, append(args, ids.from)
	}
	if ids.to != 0 {
		scope, args = scope+timelineToID, append(args, ids.to)
	}
	if !window.Since.IsZero() {
		scope, args = scope+timelineSince, append(args, window.Since.UTC())
	}
	if !window.Until.IsZero() {
		scope, args = scope+timelineUntil, append(args, window.Until.UTC())
	}
	return scope, args
}

// hasDeploymentHistory reports whether id is a deployment of the tenant,
// live or deleted: the parent its events take their tenant from.
func (t *TenantStore) hasDeploymentHistory(id uint) (bool, error) {
	var n int64
	if err := t.deployments(t.reader()).Where("id = ?", id).Count(&n).Error; err != nil || n > 0 {
		return n > 0, err
	}
	err := t.deletedDeployments(t.reader()).Where("id = ?", id).Count(&n).Error
	return n > 0, err
}

// InstanceTimeline is TenantStore.InstanceTimeline across tenants, for the
// assistant's context, which reads an instance it was given by id.
func (s *Store) InstanceTimeline(uuid string, before uint, limit int) ([]InstanceEvent, error) {
	if uuid == "" {
		return nil, nil
	}
	return eventTimeline(acrossTenants(s.reader()).db, "instance_uuid = ?", []any{uuid}, before, limit)
}

// DeploymentTimeline is TenantStore.DeploymentTimeline across tenants.
func (s *Store) DeploymentTimeline(deploymentID uint, before uint, limit int) ([]InstanceEvent, error) {
	return s.DeploymentTimelineIn(deploymentID, EventWindow{}, before, limit)
}

// DeploymentTimelineIn is TenantStore.DeploymentTimelineIn across tenants,
// for the monitor's reads of a deployment by id in its time range: a bounded
// range of the (deployment_id, id) index, however long the history.
func (s *Store) DeploymentTimelineIn(deploymentID uint, window EventWindow, before uint, limit int) ([]InstanceEvent, error) {
	if deploymentID == 0 {
		return nil, nil
	}
	scope, args, empty, err := s.deploymentTimelineScope(deploymentID, window)
	if err != nil || empty {
		return nil, err
	}
	return eventTimeline(acrossTenants(s.reader()).db, scope, args, before, limit)
}

// eventTimeline runs the timeline query over db, a handle's read pool, with
// scope, one of the package's constant predicates, and its arguments. A
// timeline page is a pure read, so it goes through the read pool like the
// other hot list and detail queries (Store.reader).
func eventTimeline(db *gorm.DB, scope string, scopeArgs []any, before uint, limit int) ([]InstanceEvent, error) {
	var evs []InstanceEvent
	args := append(append([]any(nil), scopeArgs...), before, before, NormalizeEventTimelineLimit(limit))
	err := db.Raw(fmt.Sprintf(eventTimelineQuery, scope), args...).Scan(&evs).Error
	return evs, err
}

// EventTargetsOfOtherTenants is which of the deployments ids, named by the
// tenant's events as the one they made room for (for_deployment,
// EventForDeployment), are another tenant's, live or deleted. Cards are
// shared by every tenant, so a yield can give one tenant's cards to
// another's deployment; the timeline then leaves that deployment unnamed
// (ADR 0099 decision 7). It reads across tenants by id: an id no deployment
// holds any more is no other tenant's, so its events read as before.
func (t *TenantStore) EventTargetsOfOtherTenants(ids []uint) (map[uint]bool, error) {
	out := map[uint]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	live, err := deploymentTenants(t.reader(), ids)
	if err != nil {
		return nil, err
	}
	var deleted []struct {
		ID       uint
		TenantID TenantID
	}
	if err := acrossTenants(t.reader()).db.Model(&DeletedDeployment{}).Select("id", "tenant_id").Where("id IN ?", ids).Scan(&deleted).Error; err != nil {
		return nil, err
	}
	for _, row := range deleted {
		live[row.ID] = row.TenantID
	}
	for id, tenant := range live {
		if tenant != t.id {
			out[id] = true
		}
	}
	return out, nil
}
