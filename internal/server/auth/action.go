package auth

// The actions are the closed vocabulary of what a management caller does
// (ADR 0101): every core action's name, the scope it acts on and the level
// a caller needs. The route table that names an action for each core route
// is api's (route_actions_table.go).
//
// Names only grow: persisted rows and the route inventory goldens name
// them, so a name is never removed or renamed. An action split later keeps
// its old name covering the new ones.

// ActionScope is what an action acts on.
type ActionScope uint8

const (
	// ScopeTenant is tenant data (ADR 0094 decision 1).
	ScopeTenant ActionScope = iota + 1
	// ScopeCatalog is a read of the platform catalog every tenant shares
	// (ADR 0099): models, images and templates.
	ScopeCatalog
	// ScopePlatform is platform data or the installation as a whole.
	ScopePlatform
)

func (s ActionScope) String() string {
	switch s {
	case ScopeTenant:
		return "tenant"
	case ScopeCatalog:
		return "catalog"
	case ScopePlatform:
		return "platform"
	}
	return "unknown"
}

// ActionLevel is whether an action needs an administrator: exactly whether its
// routes needed one before actions existed. Every route of one action has
// the same level.
type ActionLevel uint8

const (
	LevelMember ActionLevel = iota + 1
	LevelAdmin
)

func (l ActionLevel) String() string {
	switch l {
	case LevelMember:
		return "member"
	case LevelAdmin:
		return "admin"
	}
	return "unknown"
}

// Action is one action of the vocabulary, by its ordinal. The ordinal is
// this process's only (a snapshot may index a bit set by it); what is
// persisted or printed is Name. The zero Action is no action.
type Action uint8

// Name is the action's "<resource>.<verb>", or "" for no action.
func (a Action) Name() string { return a.def().name }

// Scope is what the action acts on.
func (a Action) Scope() ActionScope { return a.def().scope }

// Level is whether the action needs an administrator.
func (a Action) Level() ActionLevel { return a.def().level }

// Valid reports whether a is one of the vocabulary's actions.
func (a Action) Valid() bool { return a > 0 && int(a) < len(actionVocabulary) }

func (a Action) String() string { return a.Name() }

func (a Action) def() actionDef {
	if !a.Valid() {
		return actionDef{}
	}
	return actionVocabulary[a]
}

// ParseAction is the action named name; false for a name outside the
// vocabulary, the audit-only names included.
func ParseAction(name string) (Action, bool) {
	a, ok := actionsByName[name]
	return a, ok
}

// AllActions is every action of the vocabulary, in ordinal order.
func AllActions() []Action {
	out := make([]Action, 0, len(actionVocabulary)-1)
	for a := Action(1); int(a) < len(actionVocabulary); a++ {
		out = append(out, a)
	}
	return out
}

type actionDef struct {
	name  string
	scope ActionScope
	level ActionLevel
}

var actionsByName = func() map[string]Action {
	m := make(map[string]Action, len(actionVocabulary))
	for _, a := range AllActions() {
		if a.Name() == "" {
			panic("auth: an action ordinal without a definition")
		}
		if _, dup := m[a.Name()]; dup {
			panic("auth: action " + a.Name() + " defined twice")
		}
		m[a.Name()] = a
	}
	return m
}()

// Audit-only names: they name the audit events of signing in and out, of what
// people do to their own account, and of the trimming of the audit log (ADR
// 0104), and grant or refuse nothing. They are not actions: ParseAction does
// not know them and no route names them.
const (
	AuditSignIn           = "auth.sign_in"
	AuditSignOut          = "auth.sign_out"
	AuditPassword         = "auth.password"
	AuditDisplayName      = "auth.display_name"
	AuditMFAEnrollStart   = "auth.mfa_enroll_start"
	AuditMFAEnrollConfirm = "auth.mfa_enroll_confirm"
	AuditMFARemove        = "auth.mfa_remove"
	AuditNoticesRead      = "auth.notices_read"
	AuditTrim             = "audit.trim"
)

// AuditOnlyActions lists the audit-only names.
func AuditOnlyActions() []string {
	return []string{
		AuditSignIn, AuditSignOut, AuditPassword, AuditDisplayName,
		AuditMFAEnrollStart, AuditMFAEnrollConfirm, AuditMFARemove, AuditNoticesRead, AuditTrim,
	}
}
