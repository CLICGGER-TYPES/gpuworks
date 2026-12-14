package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
)

// noLimit is a creation without a tenant capacity.
func noLimit() *TenantLimit { return nil }

var errFull = messages.NewProductError("ACME_TENANTS_FULL", "the tenants are full", nil)

// limitOf is a tenant capacity of max with errFull as its refusal.
func limitOf(max int64) func() *TenantLimit {
	return func() *TenantLimit { return &TenantLimit{Max: max, Refuse: errFull} }
}

func tenantCount(t *testing.T, s *Store) int64 {
	t.Helper()
	var n int64
	if err := s.DB().Model(&Tenant{}).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func tenancyVersion(t *testing.T, s *Store) int {
	t.Helper()
	markers, err := s.PluginMarkers()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range markers {
		if m.Name == TenancyMarker {
			return m.Version
		}
	}
	return 0
}

// A tenant is created with its slug and trimmed name, readable by id and
// slug; the first creation raises the tenancy marker to the version this
// build reads, which the standalone files' record and the release floor
// name too, and a second creation leaves it there.
//
//	go test -tags tenantguard -run 'TestCreateTenant|TestATenant' ./internal/server/store/
func TestCreateTenantCreatesItAndRaisesTheTenancyMarker(t *testing.T) {
	if TenancyMarkerVersion != sqliteutil.SecondTenantTenancy || OneTenantMarkerVersion >= TenancyMarkerVersion {
		t.Fatalf("the store raises tenancy to %d, the standalone files name %d", TenancyMarkerVersion, sqliteutil.SecondTenantTenancy)
	}
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	if v := tenancyVersion(t, s); v != OneTenantMarkerVersion {
		t.Fatalf("tenancy before any tenant = %d", v)
	}
	got, err := s.CreateTenant(ctx, NewTenant{Slug: "east-2", Name: "  East branch  "}, noLimit)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tenant.ID <= DefaultTenantID || got.Tenant.Slug != "east-2" || got.Tenant.Name != "East branch" || got.Tenant.CreatedAt.IsZero() || got.Admin != nil {
		t.Fatalf("created = %+v", got)
	}
	if byID, err := s.TenantByID(ctx, got.Tenant.ID); err != nil || byID.Slug != "east-2" {
		t.Fatalf("by id = %+v, %v", byID, err)
	}
	if v := tenancyVersion(t, s); v != TenancyMarkerVersion {
		t.Fatalf("tenancy after the first tenant = %d, want %d", v, TenancyMarkerVersion)
	}
	if _, err := s.CreateTenant(ctx, NewTenant{Slug: "west", Name: "West"}, noLimit); err != nil {
		t.Fatal(err)
	}
	if v := tenancyVersion(t, s); v != TenancyMarkerVersion || tenantCount(t, s) != 3 {
		t.Fatalf("after the second tenant: tenancy %d, tenants %d", v, tenantCount(t, s))
	}
}

// A slug or name outside the rule, and a slug another tenant has (the
// default tenant's among them), create nothing and leave the marker alone.
func TestCreateTenantRefusesASlugOrNameOutsideTheRule(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	for _, c := range []struct {
		slug, name string
		want       error
	}{
		{"a", "A", ErrTenantSlugInvalid},
		{strings.Repeat("a", MaxTenantSlug+1), "A", ErrTenantSlugInvalid},
		{"2east", "A", ErrTenantSlugInvalid},
		{"-east", "A", ErrTenantSlugInvalid},
		{"east-", "A", ErrTenantSlugInvalid},
		{"East", "A", ErrTenantSlugInvalid},
		{"ea_st", "A", ErrTenantSlugInvalid},
		{"", "A", ErrTenantSlugInvalid},
		{"east", "", ErrTenantNameInvalid},
		{"east", "   ", ErrTenantNameInvalid},
		{"east", strings.Repeat("名", MaxTenantName+1), ErrTenantNameInvalid},
		{"east", "a\x07b", ErrTenantNameInvalid},
		{"east", "\xff", ErrTenantNameInvalid},
		{DefaultTenantSlug, "Again", ErrTenantSlugTaken},
	} {
		if _, err := s.CreateTenant(ctx, NewTenant{Slug: c.slug, Name: c.name}, noLimit); !errors.Is(err, c.want) {
			t.Errorf("slug %q name %q = %v, want %v", c.slug, c.name, err, c.want)
		}
	}
	if n := tenantCount(t, s); n != 1 || tenancyVersion(t, s) != OneTenantMarkerVersion {
		t.Fatalf("refused creations left %d tenants, tenancy %d", n, tenancyVersion(t, s))
	}
	if _, err := s.CreateTenant(ctx, NewTenant{Slug: "ea", Name: strings.Repeat("名", MaxTenantName)}, noLimit); err != nil {
		t.Fatalf("the shortest slug and the longest name: %v", err)
	}
	if _, err := s.CreateTenant(ctx, NewTenant{Slug: "ea", Name: "Other"}, noLimit); !errors.Is(err, ErrTenantSlugTaken) {
		t.Fatalf("a taken slug = %v", err)
	}
	if _, err := s.CreateTenant(ctx, NewTenant{Slug: "a" + strings.Repeat("0", MaxTenantSlug-1), Name: "Long"}, noLimit); err != nil {
		t.Fatalf("the longest slug: %v", err)
	}
}

// The capacity counts every tenant, the default one included, in the write
// transaction: a creation past it is refused with the capacity's own
// refusal and creates nothing; lowering it below the tenants there are
// removes none of them; without a capacity there is no limit.
func TestCreateTenantIsHeldToTheTenantCapacity(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	_, err := s.CreateTenant(ctx, NewTenant{Slug: "east", Name: "East"}, limitOf(1))
	if !errors.Is(err, ErrTenantCapacityReached) || !errors.Is(err, errFull) {
		t.Fatalf("past a capacity of 1 (the default tenant) = %v", err)
	}
	if tenantCount(t, s) != 1 || tenancyVersion(t, s) != OneTenantMarkerVersion {
		t.Fatal("a refused creation created something")
	}
	if _, err := s.CreateTenant(ctx, NewTenant{Slug: "east", Name: "East"}, limitOf(2)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTenant(ctx, NewTenant{Slug: "west", Name: "West"}, limitOf(2)); !errors.Is(err, errFull) {
		t.Fatalf("the third tenant under 2 = %v", err)
	}
	// The capacity is judged before the slug: a full installation refuses
	// with the capacity whatever the slug.
	if _, err := s.CreateTenant(ctx, NewTenant{Slug: "east", Name: "East"}, limitOf(2)); !errors.Is(err, errFull) {
		t.Fatalf("a taken slug at capacity = %v", err)
	}
	if _, err := s.CreateTenant(ctx, NewTenant{Slug: "west", Name: "West"}, limitOf(1)); !errors.Is(err, errFull) || tenantCount(t, s) != 2 {
		t.Fatalf("a capacity below the tenants there are: %v, %d tenants", err, tenantCount(t, s))
	}
	if _, err := s.CreateTenant(ctx, NewTenant{Slug: "west", Name: "West"}, noLimit); err != nil {
		t.Fatal(err)
	}
}

// A limit that is not read yet refuses every creation with its own
// refusal, whatever the tenants are, and creates nothing: before the
// transaction, and in it when the capacity stopped being known in
// between (a leadership term that ended). A creation given no limit
// function creates nothing either.
//
//	go test -tags tenantguard ./internal/server/store -run TestCreateTenantRefusesWhileTheCapacityIsNotRead
func TestCreateTenantRefusesWhileTheCapacityIsNotRead(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	notRead := &TenantLimit{Max: 50, Refuse: messages.NewProductError("NOT_READ", "not read", nil), NotRead: true}
	asked := 0
	for name, limit := range map[string]func() *TenantLimit{
		"before the transaction": func() *TenantLimit { return notRead },
		"in the transaction": func() *TenantLimit {
			asked++
			if asked == 1 {
				return &TenantLimit{Max: 50, Refuse: errFull}
			}
			return notRead
		},
	} {
		_, err := s.CreateTenant(context.Background(), NewTenant{Slug: "east", Name: "East"}, limit)
		var pe *messages.ProductError
		if !errors.Is(err, ErrTenantCapacityNotRead) || errors.Is(err, ErrTenantCapacityReached) || !errors.As(err, &pe) || pe.Code() != "NOT_READ" {
			t.Fatalf("%s: a creation while the capacity is not read = %v", name, err)
		}
		if tenantCount(t, s) != 1 || tenancyVersion(t, s) != OneTenantMarkerVersion {
			t.Fatalf("%s: a refused creation created something", name)
		}
	}
	if asked != 2 {
		t.Fatalf("the limit was asked %d times, want before and in the transaction", asked)
	}
	if _, err := s.CreateTenant(context.Background(), NewTenant{Slug: "east", Name: "East"}, nil); !errors.Is(err, ErrTenantLimitMissing) || tenantCount(t, s) != 1 || tenancyVersion(t, s) != OneTenantMarkerVersion {
		t.Fatalf("a creation given no limit = %v, %d tenants, tenancy marker %d", err, tenantCount(t, s), tenancyVersion(t, s))
	}
}

// Two creations racing for the last place: exactly one is created, the
// count being read inside each write transaction.
func TestCreateTenantCountsInsideTheWriteTransaction(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	const racers = 6
	errs := make([]error, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.CreateTenant(ctx, NewTenant{Slug: "racer-" + string(rune('a'+i)), Name: "Racer"}, limitOf(2))
		}()
	}
	wg.Wait()
	created := 0
	for _, err := range errs {
		switch {
		case err == nil:
			created++
		case !errors.Is(err, errFull):
			t.Fatalf("a racer failed otherwise: %v", err)
		}
	}
	if created != 1 || tenantCount(t, s) != 2 {
		t.Fatalf("%d created, %d tenants; want exactly one past the default", created, tenantCount(t, s))
	}
}

// The first administrator is created in the new tenant, as an
// administrator, with its password; one outside the account rules creates
// neither it nor the tenant.
func TestCreateTenantCreatesItsFirstAdministrator(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	for _, c := range []struct {
		admin NewTenantAdmin
		want  error
	}{
		{NewTenantAdmin{Username: " ops", Password: "correct-horse-battery"}, ErrUsernameInvalid},
		{NewTenantAdmin{Username: "ops", DisplayName: "a\x07b"}, ErrDisplayNameInvalid},
		{NewTenantAdmin{Username: "ops", Password: "short"}, auth.ErrPasswordPolicy},
	} {
		if _, err := s.CreateTenant(ctx, NewTenant{Slug: "east", Name: "East", Admin: &c.admin}, noLimit); !errors.Is(err, c.want) {
			t.Errorf("%+v = %v, want %v", c.admin, err, c.want)
		}
	}
	if tenantCount(t, s) != 1 {
		t.Fatal("a refused administrator left its tenant")
	}
	got, err := s.CreateTenant(ctx, NewTenant{Slug: "east", Name: "East", Admin: &NewTenantAdmin{Username: "ops", DisplayName: " Ops lead ", Password: "correct-horse-battery"}}, noLimit)
	if err != nil {
		t.Fatal(err)
	}
	a := got.Admin
	if a == nil || a.TenantID != got.Tenant.ID || a.Username != "ops" || a.DisplayName != "Ops lead" || !a.IsAdmin() || a.PasswordHash == "" || a.PasswordHash == "correct-horse-battery" {
		t.Fatalf("admin = %+v", a)
	}
	stored, err := s.InTenant(got.Tenant.ID).UserByID(a.ID)
	if err != nil || !stored.IsAdmin() || !auth.VerifyPassword("correct-horse-battery", stored.PasswordHash) {
		t.Fatalf("stored admin = %+v, %v", stored, err)
	}
	if _, err := s.UserByID(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the admin read in the default tenant = %v", err)
	}
	// Without a password it has none and signs in through a linked
	// identity later.
	got, err = s.CreateTenant(ctx, NewTenant{Slug: "west", Name: "West", Admin: &NewTenantAdmin{Username: "ops"}}, noLimit)
	if err != nil || got.Admin == nil || got.Admin.PasswordHash != "" || !got.Admin.IsAdmin() {
		t.Fatalf("admin without a password = %+v, %v", got.Admin, err)
	}
}

// A failure of any write inside the transaction (here the administrator's
// insert) rolls the tenant and the marker back with it.
func TestCreateTenantRollsBackWhole(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	boom := errors.New("the users insert failed")
	const name = "test:fail_users_insert"
	if err := s.DB().Callback().Create().Before("gorm:create").Register(name, func(db *gorm.DB) {
		if db.Statement.Table == "users" {
			_ = db.AddError(boom)
		}
	}); err != nil {
		t.Fatal(err)
	}
	_, err := s.CreateTenant(context.Background(), NewTenant{Slug: "east", Name: "East", Admin: &NewTenantAdmin{Username: "ops"}}, noLimit)
	if err := s.DB().Callback().Create().Remove(name); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, boom) {
		t.Fatalf("create = %v", err)
	}
	if tenantCount(t, s) != 1 || tenancyVersion(t, s) != OneTenantMarkerVersion {
		t.Fatalf("a failed creation left %d tenants, tenancy %d", tenantCount(t, s), tenancyVersion(t, s))
	}
	if _, err := s.CreateTenant(context.Background(), NewTenant{Slug: "east", Name: "East", Admin: &NewTenantAdmin{Username: "ops"}}, noLimit); err != nil {
		t.Fatalf("the same creation after the failure: %v", err)
	}
}
