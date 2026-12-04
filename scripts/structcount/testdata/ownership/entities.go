// Package ownership is a fixture for the ownership measure: entity types
// whose `// Ownership:` lines are right, wrong, missing or unlisted, child
// types whose parents are right or wrong, next to types the measure ignores.
package ownership

// Account is listed as tenant data and says so.
//
// Ownership: tenant.
type Account struct {
	ID   uint   `gorm:"primaryKey"`
	Name string `gorm:"size:64"`
}

// Node is listed as platform data and says so.
//
// Ownership: platform.
type Node struct {
	ID uint `gorm:"primaryKey"`
}

// Session is listed as tenant data but says platform.
//
// Ownership: platform.
type Session struct {
	Hash string `gorm:"primaryKey"`
}

// Token is listed as tenant data and has no ownership line.
type Token struct {
	Hash string `gorm:"primaryKey"`
}

// Orphan is an entity in neither list.
//
// Ownership: tenant.
type Orphan struct {
	ID uint `gorm:"primaryKey"`
}

type (
	// Grouped is listed as platform data, in a grouped declaration.
	//
	// Ownership: platform.
	Grouped struct {
		ID uint `gorm:"primaryKey"`
	}
)

// View has no GORM tag: it is not a table, so it needs no line.
type View struct {
	Name string `json:"name"`
}

// row is unexported: a frozen migration shape, not an entity.
type row struct {
	ID uint `gorm:"primaryKey"`
}

// Entry is a child of Account, listed as a child, and says so.
//
// Ownership: tenant, from Account.
type Entry struct {
	AccountID uint `gorm:"primaryKey"`
}

// Grant is a child of two parents, each by its own key.
//
// Ownership: tenant, from Account and Ledger.
type Grant struct {
	AccountID uint `gorm:"primaryKey"`
	LedgerID  uint `gorm:"primaryKey"`
}

// Ledger is listed as tenant data that stores its tenant, but writes the
// child form.
//
// Ownership: tenant, from Account.
type Ledger struct {
	ID uint `gorm:"primaryKey"`
}

// Link names a platform type as its parent.
//
// Ownership: tenant, from Account and Node.
type Link struct {
	ID uint `gorm:"primaryKey"`
}

// Event names a parent that is no entity here, as the second of two.
//
// Ownership: tenant, from Account or Missing.
type Event struct {
	ID uint `gorm:"primaryKey"`
}

// Nested takes its tenant from another child, which stores none.
//
// Ownership: tenant, from Entry.
type Nested struct {
	ID uint `gorm:"primaryKey"`
}

// Step is listed as a child but writes the plain tenant form.
//
// Ownership: tenant.
type Step struct {
	ID uint `gorm:"primaryKey"`
}

// Twin names one parent twice.
//
// Ownership: tenant, from Account and Account.
type Twin struct {
	ID uint `gorm:"primaryKey"`
}

// Odd writes a form the measure does not know.
//
// Ownership: tenant, from account.
type Odd struct {
	ID uint `gorm:"primaryKey"`
}

// Bare is listed as a child and has no ownership line.
type Bare struct {
	ID uint `gorm:"primaryKey"`
}
