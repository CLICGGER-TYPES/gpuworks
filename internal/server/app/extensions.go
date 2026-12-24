package app

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/leaderterm"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/webui"
)

// Extensions are what a separately built server adds to this one: compiled
// modules and, optionally, its own console build. The zero value is the
// community server, unchanged. The contract is described in
// docs/dev/extensions.md.
type Extensions struct {
	// Modules are started in this order: their migrations run when the
	// store opens, their Init after the API dependencies are built and
	// before the router, their services with the server's own loops.
	Modules []Module
	// UI is the console build the server serves, laid out like
	// internal/server/webui/dist (index.html at its root); nil serves the
	// embedded community console.
	UI fs.FS
}

// Module is one compiled extension. Its name is its stable id: the
// server.yaml section extensions.<name>, the namespace of its migrations and
// tables, and the label on its log records.
type Module interface {
	// Name follows [a-z][a-z0-9_]{1,31}.
	Name() string
}

// Migrator is optional on a Module: the schema of its own tables. The set's
// Namespace must be the module's name; the store runs it right after the
// core migrations, in New and in the maintenance commands (migrate,
// reset-password, support-bundle).
type Migrator interface {
	Migrations() store.MigrationSet
}

// AuditStoreUser is optional on a Module: a build with one keeps audit events
// (ADR 0104) in the main database. The build that keeps them once must keep
// them from then on: one without such a module refuses the database
// (AUDIT_REQUIRED). The replicated database does not keep them yet.
type AuditStoreUser interface{ UsesAuditStore() }

// Initializer is optional on a Module: Init registers what the module adds
// through the Host. It runs once per New, in module order, before the API
// router is built; the Host refuses registrations after it returns. An error
// stops New, which closes the store again.
type Initializer interface {
	Init(ctx context.Context, h *Host) error
}

// ClosedMemberAnswerer is optional on a Module: it answers bounded
// member-authenticated questions on the member's enrollment listener
// (POST /_cluster/x/<module>) even while the member's business is closed and
// without requiring a database leader. Question and answer are each at most
// MemberQuestionLimit bytes.
type ClosedMemberAnswerer interface {
	AnswerClosedMember(ctx context.Context, cfg Config, question []byte) ([]byte, error)
}

// ClosedMemberStreamer is optional on a Module: it streams a
// member-authenticated response on the member's enrollment listener
// (POST /_cluster/x/<module>/stream) even while the member's business is
// closed and without requiring a database leader. Question is at most
// MemberQuestionLimit bytes; at most one stream runs on a member at a time,
// under an independent write deadline.
type ClosedMemberStreamer interface {
	StreamClosedMember(ctx context.Context, cfg Config, question []byte, w http.ResponseWriter) error
}

// Service is optional on a Module: a background loop the server runs with
// its own background loops. Run returns when ctx is done; an error it returns
// before that is logged and the loop is not restarted until its next start. A
// service placed OnLeader runs in each of this member's leadership terms and
// is stopped when a term ends, so Run must tolerate being called again after
// it returned, and should start each call from the replicated store rather
// than from what an earlier call kept in memory.
type Service interface {
	Run(ctx context.Context) error
	// Placement is where Run runs among the members of a control-plane
	// cluster (ADR 0109 decision 2): OnLeader, or OnEveryMember with the
	// reason it must run on every member. A single server runs it either way.
	// A service whose actions change the replicated store or the world
	// outside the server belongs OnLeader, and then implements
	// LeaderHandover too.
	Placement() (where ServicePlacement, reason string)
}

// ServicePlacement is where a module's Service runs among cluster members.
// Its zero value is refused.
type ServicePlacement = leaderterm.Placement

// LeaderHandover is required of a Service placed OnLeader: Handover says what
// the next leadership term, which may run on another member, makes of the
// work a term of the service had in flight when it ended (ADR 0109
// decision 2, the term handover amendment). New refuses a service OnLeader
// without it, and one OnEveryMember with it.
type LeaderHandover interface {
	Handover() ServiceHandover
}

// ServiceHandover is a leader-only service's handover: Resumes or Forgets.
// Its zero value is refused.
type ServiceHandover = leaderterm.Handover

// Resumes says the next term picks up what an earlier term left in flight,
// and from where it reads that back (the replicated store, never this
// member's memory).
func Resumes(from string) ServiceHandover { return leaderterm.Resumes(from) }

// Forgets says what a term had in flight is lost when it ends, and why that
// is acceptable.
func Forgets(why string) ServiceHandover { return leaderterm.Forgets(why) }

const (
	// OnLeader runs the service only while this member leads scheduling.
	OnLeader ServicePlacement = leaderterm.LeaderOnly
	// OnEveryMember runs it on every member whose business is open.
	OnEveryMember ServicePlacement = leaderterm.EveryMember
)

var moduleNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

// validate refuses a module list the server cannot compose: a nil module, a
// name outside the grammar or used twice, or a migration set under another
// namespace. It runs before the store opens.
func (e Extensions) validate() error {
	seen := map[string]bool{}
	for i, m := range e.Modules {
		if m == nil {
			return fmt.Errorf("extension module %d is nil", i+1)
		}
		name := m.Name()
		switch {
		case !moduleNamePattern.MatchString(name):
			return fmt.Errorf("extension module name %q does not match [a-z][a-z0-9_]{1,31}", name)
		case seen[name]:
			return fmt.Errorf("extension module %q is registered twice", name)
		case name == pluginsModuleName:
			return fmt.Errorf("extension module name %q is the built-in plugin host's", name)
		}
		seen[name] = true
		if mig, ok := m.(Migrator); ok {
			if ns := mig.Migrations().Namespace; ns != name {
				return fmt.Errorf("extension module %q: its migrations use namespace %q; a module's namespace is its name", name, ns)
			}
		}
	}
	return nil
}

// MigrationSets are the migration sets of the modules that have one, in
// module order: what store.OpenWith takes for this build.
func MigrationSets(ext Extensions) []store.MigrationSet {
	var out []store.MigrationSet
	for _, m := range ext.Modules {
		if mig, ok := m.(Migrator); ok {
			out = append(out, mig.Migrations())
		}
	}
	return out
}

// AuditEnabled reports whether this build keeps audit events: whether a module
// is an AuditStoreUser.
func AuditEnabled(ext Extensions) bool {
	return slices.ContainsFunc(ext.Modules, func(m Module) bool {
		_, uses := m.(AuditStoreUser)
		return uses
	})
}

// ModuleNames are the modules' names, in order: the server.yaml extensions
// sections this build reads.
func ModuleNames(ext Extensions) []string {
	out := make([]string, 0, len(ext.Modules))
	for _, m := range ext.Modules {
		if m != nil {
			out = append(out, m.Name())
		}
	}
	return out
}

// ui is the console build to serve.
func (e Extensions) ui() fs.FS {
	if e.UI != nil {
		return e.UI
	}
	return webui.FS()
}
