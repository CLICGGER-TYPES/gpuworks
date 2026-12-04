//go:build tenantguard

package store

import (
	"slices"
	"testing"
)

// Run with the tag that compiles the check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantGuard.*Child' ./internal/server/store/

// A parent predicate given as part of a group of conditions counts like one
// given on its own: a struct or map with several fields, a nested Where. A
// group with an OR in it is not ANDed at the top and does not count.
func TestTenantGuardReadsParentsInsideGroupedConditions(t *testing.T) {
	_, first, _ := openChildFixture(t)
	h := probeTenantGuard(first.db())
	var grants []fixtureGrant
	var evs []fixtureEvent

	passed(t, "a struct with both keys", h.Where(&fixtureGrant{KeyID: 1, DeploymentID: 1}).Find(&grants).Error)
	passed(t, "a map with both keys", h.Where(map[string]any{"key_id": 1, "deployment_id": 1}).Find(&grants).Error)
	passed(t, "a nested Where with another condition", h.Where(h.Where("deployment_id = ?", 1).Where("kind = ?", "a")).Find(&evs).Error)
	passed(t, "a Where nested twice", h.Where(h.Where(h.Where("deployment_id = ?", 1).Where("kind = ?", "a")).Where("id > ?", 0)).Find(&evs).Error)

	refused(t, "a struct with another tenant's deployment", h.Where(&fixtureGrant{KeyID: 1, DeploymentID: 2}).Find(&grants).Error)
	refused(t, "a map with another tenant's key", h.Where(map[string]any{"key_id": 2, "deployment_id": 1}).Find(&grants).Error)
	refused(t, "a nested Where with another tenant's deployment", h.Where(h.Where("deployment_id = ?", 2).Where("kind = ?", "a")).Find(&evs).Error)
	refused(t, "a nested Where with an OR", h.Where(h.Where("deployment_id = ?", 1).Or("kind = ?", "a")).Find(&evs).Error)
	refused(t, "a key predicate under BETWEEN", h.Where("id BETWEEN 0 AND deployment_id = ?", 1).Find(&evs).Error)
	refused(t, "a key predicate under CASE", h.Where("CASE WHEN 1 AND deployment_id = ? AND 1 THEN 1 ELSE 1 END", 1).Find(&evs).Error)
	passed(t, "a key predicate beside a BETWEEN of its own", h.Where("deployment_id = ?", 1).Where("id BETWEEN ? AND ?", 0, 9).Find(&evs).Error)
	refused(t, "a key predicate inside a literal", h.Where("id > ? AND kind <> ' AND deployment_id = ? AND '", 0, 1).Find(&evs).Error)
	refused(t, "a nested Where with a bare OR", h.Where(h.Where("deployment_id = ?", 1).Where("kind = ?\nOR 1 = 1", "a")).Find(&evs).Error)
}

// A parent subquery may qualify its columns with the parent's name.
func TestTenantGuardAcceptsAQualifiedParentSubquery(t *testing.T) {
	_, first, _ := openChildFixture(t)
	h := probeTenantGuard(first.db())
	sub := h.Model(&fixtureDeployment{}).Select("fixture_deployments.id").
		Where("fixture_deployments.tenant_id = ?", DefaultTenantID).Where("fixture_deployments.state = ?", "running")
	if got := eventDeployments(t, "a qualified parent subquery", h.Where("deployment_id IN (?)", sub)); !slices.Equal(got, []uint{1}) {
		t.Fatalf("read by a qualified subquery = %v, want [1]", got)
	}
	refused(t, "a qualified parent subquery of another tenant", h.Where("deployment_id IN (?)",
		h.Model(&fixtureDeployment{}).Select("fixture_deployments.id").Where("fixture_deployments.tenant_id = ?", 2)).Find(&[]fixtureEvent{}).Error)
}

// Preload and Association run their statements on the handle's marked
// session, so the child rules hold for them: a preload names the parents
// the outer read loaded (of the handle's tenant), an association its one
// parent; an association write that would take a row from another tenant,
// leave rows without a parent or upsert by the child's id is refused.
func TestTenantGuardChecksPreloadsAndAssociationsOfChildren(t *testing.T) {
	st, first, _ := openChildFixture(t)
	h := probeTenantGuard(first.db())

	var deps []fixtureDeployment
	passed(t, "a preload of the handle's deployments' events", h.Preload("Events").Where("tenant_id = ?", DefaultTenantID).Find(&deps).Error)
	if len(deps) != 1 || len(deps[0].Events) != 1 || deps[0].Events[0].DeploymentID != 1 {
		t.Fatalf("preloaded = %+v, want deployment 1 with its one event", deps)
	}
	passed(t, "a preload with a condition", h.Preload("Events", "kind = ?", "a").Where("tenant_id = ?", DefaultTenantID).Find(&deps).Error)

	mine, theirs := fixtureDeployment{ID: 1, TenantID: 1}, fixtureDeployment{ID: 2, TenantID: 2}
	var evs []fixtureEvent
	passed(t, "an association read of the handle's deployment", h.Model(&mine).Association("Events").Find(&evs))
	if len(evs) != 1 || evs[0].DeploymentID != 1 {
		t.Fatalf("association read = %+v, want deployment 1's event", evs)
	}
	refused(t, "an association read of another tenant's deployment", h.Model(&theirs).Association("Events").Find(&evs))

	var their fixtureEvent
	if err := st.DB().Where("deployment_id = ?", 2).First(&their).Error; err != nil {
		t.Fatal(err)
	}
	refused(t, "appending another tenant's event", h.Model(&mine).Association("Events").Append(&their))
	refused(t, "clearing an association, which leaves its rows without a parent", h.Model(&mine).Association("Events").Clear())
	refused(t, "creating a deployment with another tenant's event", h.Create(&fixtureDeployment{TenantID: 1, Events: []fixtureEvent{{ID: their.ID, Kind: "z"}}}).Error)

	if err := st.DB().First(&their, their.ID).Error; err != nil || their.DeploymentID != 2 || their.Kind != "a" {
		t.Fatalf("the second tenant's event = %+v (%v), want it unchanged", their, err)
	}
}
