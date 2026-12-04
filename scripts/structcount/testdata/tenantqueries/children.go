package tenantqueries

import "gorm.io/gorm"

// Event is a tenant child table: it stores no tenant and takes it from its
// deployment.
type Event struct {
	ID           uint
	DeploymentID uint
}

// Point is a second child, of another parent.
type Point struct {
	ID    uint
	RunID uint
}

// events binds the parent rows the handle read: the child-table helper of
// Event.
func (t *TenantStore) events(db *gorm.DB, deploymentID uint) *gorm.DB {
	return db.Model(&Event{}).Where("deployment_id = ?", deploymentID)
}

// points is the child-table helper of Point.
func (t *TenantStore) points(db *gorm.DB, runID uint) *gorm.DB {
	return db.Model(&Point{}).Where("run_id = ?", runID)
}

func childForms(t *TenantStore, tx *gorm.DB) {
	var events []Event
	var n int64
	t.events(tx, 1).Find(&events)
	t.events(tx, 1).Where("id > ?", 0).Delete(&Event{})
	tx.Create(&Event{DeploymentID: 1})             // an insert: the dynamic check reads its parent
	tx.Where("deployment_id = ?", 1).Find(&events) // counted
	// A tenant helper adds tenant_id, which a child does not have.
	t.users(tx).Find(&events)                       // counted
	tx.Model(&Event{}).Where("id = ?", 1).Count(&n) // counted
	tx.Model(&Event{}).Update("deployment_id", 2)   // counted
	t.points(tx, 1).Find(&[]Point{})
	// A helper of another child does not scope this one.
	t.events(tx, 1).Find(&[]Point{}) // counted
}
