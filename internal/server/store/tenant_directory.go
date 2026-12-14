package store

import (
	"context"
	"errors"
	"time"
)

// MaxTenantReadBatch is the most tenants one TenantDirectory page holds.
const MaxTenantReadBatch = 500

var (
	// ErrTenantReadBatch: a TenantDirectory call asked for fewer than one or
	// more than MaxTenantReadBatch tenants.
	ErrTenantReadBatch = errors.New("tenant read: between 1 and 500 tenants per page")
	// ErrTenantNotFound: no tenant has the slug TenantBySlug or the id
	// TenantByID was given.
	ErrTenantNotFound = errors.New("tenant read: no tenant has this slug or id")
)

// TenantSummary is a tenant as a reader outside the core sees it: what names
// it, never what it owns.
type TenantSummary struct {
	ID TenantID
	// Slug names the tenant in its sign-in path; it never changes.
	Slug string
	// Name is the tenant's display name.
	Name      string
	CreatedAt time.Time
	// Disabled is the tenant's disable, nil while it is enabled (ADR 0100
	// decision 5).
	Disabled *TenantDisable
}

// TenantDirectoryPage is one page of TenantDirectory.
type TenantDirectoryPage struct {
	Tenants []TenantSummary
	// Next is the cursor of the following page, 0 when this one is the last.
	Next TenantID
}

// TenantDirectory is a page of every tenant in creation order (ascending
// id), the default tenant first, starting after the tenant whose id is
// cursor (0 for the first page), at most limit tenants
// (1..MaxTenantReadBatch, else ErrTenantReadBatch). Tenants are never
// deleted and ids are never reused, so a tenant created between
// pages neither shifts nor repeats the rest. Each page is one primary-key
// range read on the read pool.
func (s *Store) TenantDirectory(ctx context.Context, cursor TenantID, limit int) (TenantDirectoryPage, error) {
	if limit < 1 || limit > MaxTenantReadBatch {
		return TenantDirectoryPage{}, ErrTenantReadBatch
	}
	var rows []tenantRow
	if err := s.reader().WithContext(ctx).Raw(tenantDirectorySQL, cursor, limit+1).Scan(&rows).Error; err != nil {
		return TenantDirectoryPage{}, err
	}
	page := TenantDirectoryPage{Tenants: tenantSummaries(rows)}
	if len(rows) > limit {
		page.Tenants = page.Tenants[:limit]
		page.Next = rows[limit-1].ID
	}
	return page, nil
}

// TenantBySlug is the tenant whose slug is slug, read by its unique index
// on the read pool; ErrTenantNotFound when there is none.
func (s *Store) TenantBySlug(ctx context.Context, slug string) (TenantSummary, error) {
	var rows []tenantRow
	if err := s.reader().WithContext(ctx).Raw(tenantBySlugSQL, slug).Scan(&rows).Error; err != nil {
		return TenantSummary{}, err
	}
	if len(rows) == 0 {
		return TenantSummary{}, ErrTenantNotFound
	}
	return rows[0].summary(), nil
}

// TenantByID is the tenant whose id is id, read by its primary key on the
// read pool; ErrTenantNotFound when there is none.
func (s *Store) TenantByID(ctx context.Context, id TenantID) (TenantSummary, error) {
	var rows []tenantRow
	if err := s.reader().WithContext(ctx).Raw(tenantByIDSQL, id).Scan(&rows).Error; err != nil {
		return TenantSummary{}, err
	}
	if len(rows) == 0 {
		return TenantSummary{}, ErrTenantNotFound
	}
	return rows[0].summary(), nil
}

// tenantDirectorySQL reads one page of tenants by primary-key range; it asks
// for one row more than the page to know whether another follows.
const tenantDirectorySQL = `SELECT ` + tenantColumns + ` FROM tenants WHERE id > ? ORDER BY id LIMIT ?`

// tenantBySlugSQL reads one tenant through the unique index on slug.
const tenantBySlugSQL = `SELECT ` + tenantColumns + ` FROM tenants WHERE slug = ?`

// tenantByIDSQL reads one tenant by its primary key.
const tenantByIDSQL = `SELECT ` + tenantColumns + ` FROM tenants WHERE id = ?`
