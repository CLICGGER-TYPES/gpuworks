package store

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// publishOwned announces a committed change of a row tenant owns: a
// deployment, an instance, a batch, a benchmark run or an API key (a private
// copy of a template goes through publishTemplate). The event stream sends the
// key only to callers who may read the row (ADR 0099), so the tenant is the
// row's, read or written by the change itself, never the default tenant for
// want of one: 0 says it is not known, and the stream then sends nobody the
// key.
func (s *Store) publishOwned(tenant TenantID, topic, key, reason string) {
	if s.Bus == nil {
		return
	}
	s.Bus.PublishTenantChange(uint(tenant), topic, key, reason)
}

// publishDeployment is publishOwned for deployment id.
func (s *Store) publishDeployment(tenant TenantID, id uint, reason string) {
	s.publishOwned(tenant, "deployment", uintKey(id), reason)
}

// publishTemplate announces a committed change of an inference template: a
// private copy's with its tenant, any other's as the shared catalog's
// (owner 0), whose keys every tenant may read.
func (s *Store) publishTemplate(owner TenantID, id uint) {
	s.publishOwned(owner, InferenceTemplateTopic, uintKey(id), "")
}

// tenantOwnedRow is a row whose tenant updateReturningTenant can answer.
type tenantOwnedRow interface{ ownerTenant() TenantID }

func (d Deployment) ownerTenant() TenantID   { return d.TenantID }
func (i Instance) ownerTenant() TenantID     { return i.TenantID }
func (b Batch) ownerTenant() TenantID        { return b.TenantID }
func (r BenchmarkRun) ownerTenant() TenantID { return r.TenantID }

// updateReturningTenant runs query, an update of T's table to updates, and
// answers the tenant of the rows it wrote (RETURNING tenant_id), so a change
// made by id alone can be announced with its tenant without another read.
// The rows are one deployment's, instance's, batch's or run's, hence one
// tenant's; the tenant is 0 when no row was written. RowsAffected and Error
// of the result mean what they do for Updates.
func updateReturningTenant[T tenantOwnedRow](query *gorm.DB, updates map[string]any) (TenantID, *gorm.DB) {
	rows := make([]T, 0, 1)
	result := query.Model(&rows).Clauses(clause.Returning{Columns: []clause.Column{{Name: "tenant_id"}}}).Updates(updates)
	if len(rows) == 0 {
		return 0, result
	}
	return rows[0].ownerTenant(), result
}
