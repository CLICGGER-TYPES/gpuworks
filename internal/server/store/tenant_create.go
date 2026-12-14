package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/displayname"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The slug and name rules of a tenant (ADR 0136 decision 11.2).
const (
	MinTenantSlug = 2
	MaxTenantSlug = 32
	MaxTenantName = displayname.MaxRunes
)

var (
	// ErrTenantSlugInvalid: a slug outside the rule (validTenantSlug).
	ErrTenantSlugInvalid = errors.New("a tenant slug is 2 to 32 characters of a-z, 0-9 and -, starting with a letter and not ending with -")
	// ErrTenantSlugTaken: another tenant has the slug.
	ErrTenantSlugTaken = errors.New("another tenant has this slug")
	// ErrTenantNameInvalid: a name that is empty once trimmed, or outside
	// the display name rule (displayname.Clean).
	ErrTenantNameInvalid = errors.New("a tenant name is 1 to 128 characters without control characters")
	// ErrTenantCapacityReached is wrapped, together with the capacity's
	// own refusal, by a creation past the tenant capacity in force.
	ErrTenantCapacityReached = errors.New("the tenant capacity is reached")
	// ErrTenantCapacityNotRead is wrapped, together with the limit's
	// refusal, by a creation while the capacity in force is not known yet
	// (TenantLimit.NotRead).
	ErrTenantCapacityNotRead = errors.New("the tenant capacity is not read yet")
	// ErrTenantLimitMissing refuses a creation given no limit function, so
	// a caller that forgets the capacity creates nothing.
	ErrTenantLimitMissing = errors.New("a tenant is created only against a tenant capacity")
)

// validTenantSlug reports whether slug follows the rule: MinTenantSlug to
// MaxTenantSlug characters of [a-z0-9-], a letter first, not "-" last.
func validTenantSlug(slug string) bool {
	if len(slug) < MinTenantSlug || len(slug) > MaxTenantSlug || slug[0] < 'a' || slug[0] > 'z' || slug[len(slug)-1] == '-' {
		return false
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// cleanTenantName is name as it is stored: trimmed, not empty, within the
// display name rule; ErrTenantNameInvalid otherwise.
func cleanTenantName(name string) (string, error) {
	clean, err := displayname.Clean(name)
	if err != nil || clean == "" {
		return "", ErrTenantNameInvalid
	}
	return clean, nil
}

// TenantLimit is the tenant capacity a creation is judged against: at most
// Max tenants, the default tenant counted, and the error a creation past it
// is refused with (the capacity's owner's notice, or the core's own when no
// owner sets one, pre-built). NotRead: the capacity in force is not known
// yet, so every creation is refused with Refuse, whatever the tenants are,
// to be tried again.
type TenantLimit struct {
	Max     int64
	Refuse  *messages.ProductError
	NotRead bool
}

// NewTenant is what CreateTenant creates: the tenant and, optionally, its
// first administrator.
type NewTenant struct {
	Slug, Name string
	Admin      *NewTenantAdmin
}

// NewTenantAdmin is the first administrator CreateTenant creates in the new
// tenant, by the rules of CreateLocalUser; Password "" gives it none.
type NewTenantAdmin struct {
	Username, DisplayName, Password string
}

// CreatedTenant is what CreateTenant created.
type CreatedTenant struct {
	Tenant TenantSummary
	// Admin is the first administrator, nil when none was asked for.
	Admin *User
}

// CreateTenant creates a tenant and, when n names one, its first
// administrator, in one write transaction (ADR 0136 decision 11): nothing
// is created when any step is refused.
//
// The rules are checked before the transaction: ErrTenantSlugInvalid,
// ErrTenantNameInvalid, then the administrator's as CreateLocalUser checks
// them (ErrUsernameInvalid, ErrDisplayNameInvalid, auth.ErrPasswordPolicy),
// its password hashed outside the transaction. Inside it, in order:
//
//   - the tenant capacity limit returns (nil for none) is judged against
//     the tenants counted in the transaction; a creation
//     past it is refused with an error wrapping ErrTenantCapacityReached
//     and the limit's Refuse (decision 11.4). It never touches existing
//     tenants. A limit that is not read yet, before the transaction or
//     in it, refuses with an error wrapping ErrTenantCapacityNotRead and
//     its Refuse. A nil limit function is ErrTenantLimitMissing: a caller
//     that means no capacity says so with a function returning nil;
//   - a slug another tenant has is ErrTenantSlugTaken, the unique index
//     behind the check;
//   - the tenant is inserted, then the administrator as a member and its
//     role set by the one function that sets roles (setRoleTx);
//   - the core marker "tenancy" is raised to TenancyMarkerVersion, so a
//     release that serves one tenant refuses the database from now on
//     (decision 8; never lowered, nothing written when it is already
//     there).
//
// The standalone data files' tenancy records are the caller's to raise
// after the commit (decision 11.6).
func (s *Store) CreateTenant(ctx context.Context, n NewTenant, limit func() *TenantLimit) (CreatedTenant, error) {
	if !validTenantSlug(n.Slug) {
		return CreatedTenant{}, ErrTenantSlugInvalid
	}
	name, err := cleanTenantName(n.Name)
	if err != nil {
		return CreatedTenant{}, err
	}
	var admin *newLocalUser
	if n.Admin != nil {
		nu, err := checkLocalUser(n.Admin.Username, n.Admin.DisplayName, n.Admin.Password)
		if err != nil {
			return CreatedTenant{}, err
		}
		if err := nu.hash(); err != nil {
			return CreatedTenant{}, err
		}
		admin = &nu
	}
	if limit == nil {
		return CreatedTenant{}, ErrTenantLimitMissing
	}
	if l := limit(); l != nil && l.NotRead {
		return CreatedTenant{}, fmt.Errorf("%w: %w", ErrTenantCapacityNotRead, l.Refuse)
	}
	var out CreatedTenant
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		out = CreatedTenant{}
		// Asked again here, so the judgement is of the capacity in force
		// at the count; it may have stopped being known since.
		if l := limit(); l != nil {
			if l.NotRead {
				return fmt.Errorf("%w: %w", ErrTenantCapacityNotRead, l.Refuse)
			}
			var count int64
			if err := tx.Model(&Tenant{}).Count(&count).Error; err != nil {
				return err
			}
			if count >= l.Max {
				return fmt.Errorf("%w: %w", ErrTenantCapacityReached, l.Refuse)
			}
		}
		var taken int64
		if err := tx.Model(&Tenant{}).Where("slug = ?", n.Slug).Count(&taken).Error; err != nil {
			return err
		}
		if taken > 0 {
			return ErrTenantSlugTaken
		}
		row := Tenant{Slug: n.Slug, Name: name, CreatedAt: time.Now().UTC()}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		out.Tenant = TenantSummary{ID: row.ID, Slug: row.Slug, Name: row.Name, CreatedAt: row.CreatedAt}
		if admin != nil {
			t, ttx := s.InTenant(row.ID), markTenant(tx, row.ID)
			u, err := t.insertLocalUserTx(ttx, *admin)
			if err != nil {
				return err
			}
			if _, err := t.setRoleTx(ttx, u, true); err != nil {
				return err
			}
			out.Admin = u
		}
		return writeCoreMarker(tx, TenancyMarker, TenancyMarkerVersion)
	})
	if err != nil {
		return CreatedTenant{}, err
	}
	return out, nil
}
