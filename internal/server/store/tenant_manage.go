package store

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

// TenantPage is the tenants at offset, at most limit (1..MaxTenantReadBatch,
// else ErrTenantReadBatch), in creation order (ascending id), the default
// tenant first, with the number of tenants: the page GET /api/v1/tenants
// answers (ADR 0136 decision 11.1). Each is one read on the read pool, the
// page an index range of the primary key.
func (s *Store) TenantPage(ctx context.Context, offset, limit int) ([]TenantSummary, int64, error) {
	if limit < 1 || limit > MaxTenantReadBatch {
		return nil, 0, ErrTenantReadBatch
	}
	if offset < 0 {
		offset = 0
	}
	total, err := s.CountTenants(ctx)
	if err != nil {
		return nil, 0, err
	}
	var rows []tenantRow
	if err := s.reader().WithContext(ctx).Raw(tenantPageSQL, limit, offset).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return tenantSummaries(rows), total, nil
}

// CountTenants is the number of tenants, the default tenant counted: what
// the tenant capacity is judged against (decision 11.4).
func (s *Store) CountTenants(ctx context.Context) (int64, error) {
	var n int64
	if err := s.reader().WithContext(ctx).Raw(`SELECT count(*) FROM tenants`).Scan(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

// RenameTenant sets the display name of tenant id (decision 11.1: a tenant's
// name is the only thing that changes; its slug never does) and answers the
// tenant as it is now. The name follows the rule CreateTenant holds it to
// (ErrTenantNameInvalid); a missing tenant is ErrTenantNotFound. Asking for
// the name it has writes nothing.
func (s *Store) RenameTenant(ctx context.Context, id TenantID, name string) (TenantSummary, error) {
	clean, err := cleanTenantName(name)
	if err != nil {
		return TenantSummary{}, err
	}
	var out TenantSummary
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row, err := tenantRowTx(tx, id)
		if err != nil {
			return err
		}
		out = row.summary()
		if out.Name == clean {
			return nil
		}
		res := tx.Model(&Tenant{}).Where("id = ?", id).Update("name", clean)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errors.New("rename tenant: the row was not updated")
		}
		out.Name = clean
		return nil
	})
	if err != nil {
		return TenantSummary{}, err
	}
	return out, nil
}

// tenantPageSQL reads one page of tenants in primary-key order.
const tenantPageSQL = `SELECT ` + tenantColumns + ` FROM tenants ORDER BY id LIMIT ? OFFSET ?`
