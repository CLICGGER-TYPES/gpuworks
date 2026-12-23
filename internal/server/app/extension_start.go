package app

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/holdpass"
	"gpuworks.ai/gpuworks/internal/server/leaderterm"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/pushstate"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// extensionSet is what the modules registered through their Hosts, and the
// services the server runs for them.
type extensionSet struct {
	apis     []api.Extension
	banners  []api.BannerSource
	features []featuregate.Feature
	// featureBy names the module that declared each static feature key.
	featureBy map[featuregate.Key]string
	// dynamic holds the feature keys installed plugin packages declare;
	// the plugins module makes it once every compiled module has declared.
	dynamic  *featuregate.DynamicSet
	source   featuregate.Source
	sourceBy string
	// answers are what each module tells the other cluster members that
	// ask it, by module name.
	answers map[string]MemberAnswerer
	// files are where each module keeps the files other members stream to
	// it, by module name (member_files.go).
	files map[string]MemberFileReceiver
	// platform limits the whole server, registered by platformBy.
	platform   api.PlatformLimiter
	platformBy string
	holders    int
	holds      *holdpass.Runner
	// services are the modules' background loops and the set's own, each
	// with its placement among cluster members.
	services []leaderterm.Worker
	closed   bool
	// plugins is the plugin administration of the built-in plugins module.
	plugins api.PluginAdmin
	// routes serves the installed plugin packages' routes.
	routes *api.DynamicExtension
	// accounts are the identity sources the modules declared and the
	// sign-in entries they offer (extension_accounts.go).
	accounts *accounts.Registry
	// finish is the API's sign-in finisher, set when the router is built
	// (api.ExtensionDeps.Finish); Host.CompleteSignIn and RefuseSignIn use
	// it while serving requests.
	finish api.SignInFinisher
	// work announces the nodes whose work went between none and some, once
	// a module reads Host.NodeFleetWork.
	work *store.NodeWorkWatch
	// pushers are the modules that declared pushed state, by name
	// (Host.DeclarePushedState); state is pushed state, which the plugins
	// module opens after every other module's Init. pushers is written
	// only during Init; state is read by modules' goroutines while it is
	// set, so it is an atomic pointer.
	pushers map[string]*modulePusher
	state   atomic.Pointer[pushstate.State]
	// recovery counts the failed instances the controller may still recover
	// in place (planning.RecoverableByNode, with the controller's own retry
	// budget) and the ranks node replacement moved off a node and may put
	// back (Retries.ReturnedRanks), for Host.NodeFleetWork and the work watch
	// alike, so both count a deployment again only when its rows moved.
	recovery *store.RecoveryCounts
}

// holdPassFloor is the least time between two passes of the scheduling
// holds a module asks for (Host.ReapplySchedulingHolds): each is a writer
// transaction over the fleet, so a holder whose answers flap costs one pass
// per floor.
const holdPassFloor = 2 * time.Second

// applySchedulingHolds is a pass of the scheduling holds over nodes, or over
// the fleet for nil.
func applySchedulingHolds(st *store.Store) holdpass.ScopedApply {
	return func(nodes []uint) ([]string, []string, error) {
		if nodes == nil {
			return st.ApplySchedulingHolds()
		}
		return st.ApplySchedulingHoldsFor(nodes)
	}
}

// startExtensions runs every module's Init, applies the scheduling holds
// they registered (and releases holds no module of this build owns), runs
// the passes they ask for afterwards with the modules' services, and hands
// the API what they added. With no modules it leaves the API exactly
// as the community server has it, apart from releasing holds a former build
// left behind. On error it stops what New has started that Run would
// otherwise stop; New closes the store.
func startExtensions(cfg Config, a *App, master string, deps *api.Deps) (err error) {
	defer func() {
		if err != nil {
			a.proxy.Close()
		}
	}()
	acctReg := accounts.NewRegistry(newAccountStore(a.store), cfg.AuthExternalProvision, a.log.With("component", "accounts"))
	if a.settings != nil {
		acctReg.SetProvisionReader(a.settings.AuthExternalProvision)
	}
	set := &extensionSet{holds: holdpass.NewScoped(applySchedulingHolds(a.termStore), a.log.With("component", "scheduling_holds"), holdPassFloor),
		accounts: acctReg}
	set.recovery = store.NewRecoveryCounts(store.RecoveryRule{Count: planning.RecoverableByNode, Attempts: a.ctrl.Retries().MaxAttempts, Returned: a.ctrl.Retries().ReturnedRanks}, store.NodeWorkMaxAge)
	set.work = store.NewNodeWorkWatch(a.store, a.log.With("component", "node_work"), store.NodeWorkFloor, store.NodeWorkMaxAge, set.recovery)
	set.services = append(set.services, leaderterm.Every("extension_node_work",
		"announces node work to the modules of this process, which may run on any member; it only reads the store", set.work.Run))
	section := serverconfig.File{Extensions: cfg.Sections}
	plugins := &pluginsModule{cfg: cfg, st: a.store, term: a.termStore, clusterMember: a.ha != nil && a.ha.clusterMember()}
	for _, m := range append(slices.Clip(cfg.Extensions.Modules), Module(plugins)) {
		name := m.Name()
		if svc, ok := m.(Service); ok {
			worker := moduleService(a, name, svc)
			if _, declared := svc.(LeaderHandover); worker.Placement == OnLeader && !declared {
				return fmt.Errorf("extension %s: service: it runs OnLeader but has no Handover; declare what the next term makes of the work a term had in flight (app.Resumes, or app.Forgets with why)", name)
			}
			if _, err := leaderterm.NewPlan(worker); err != nil {
				return fmt.Errorf("extension %s: service: %w", name, err)
			}
			set.services = append(set.services, worker)
		} else if _, runs := m.(interface{ Run(context.Context) error }); runs {
			// A module written before services declared a placement would
			// otherwise stop being run, silently.
			return fmt.Errorf("extension %s: service: it has Run but no Placement; declare where it runs (app.OnLeader, or app.OnEveryMember with the reason)", name)
		}
		starter, ok := m.(Initializer)
		if !ok {
			continue
		}
		h := &Host{app: a, name: name, log: a.log.With("module", name), bus: a.bus, dataDir: cfg.DataDir, cfg: cfg,
			install: a.settings.installID, master: master, section: section, st: a.store, reg: set}
		if h.tables, err = a.store.ExtensionTables(name); err != nil && !errors.Is(err, store.ErrUnknownNamespace) {
			return err
		}
		if err = starter.Init(context.Background(), h); err != nil {
			return fmt.Errorf("extension %s: init: %w", name, err)
		}
	}
	set.closed = true
	set.plugins = pluginAdmin{plugins.bridge}
	set.routes = newPluginRoutes(plugins.bridge).Dynamic()
	if released, err := a.store.ReleaseUnownedHolds(); err != nil {
		return fmt.Errorf("release scheduling holds no extension owns: %w", err)
	} else if len(released) > 0 {
		a.log.Info("released nodes held by an extension this server does not run", "nodes", len(released))
	}
	if set.holders > 0 {
		held, released, err := a.store.ApplySchedulingHolds()
		if err != nil {
			return fmt.Errorf("apply extension scheduling holds: %w", err)
		}
		a.log.Info("applied extension scheduling holds", "held", len(held), "released", len(released))
		// A pass writes the holds into the replicated store.
		// Each term begins with a pass over the whole fleet: the holds were
		// last applied by whichever member led before.
		holds := set.holds
		set.services = append(set.services, leaderterm.Leader("extension_scheduling_holds",
			leaderterm.Resumes("the holds in the store: each term begins with a pass over the whole fleet"),
			func(ctx context.Context) {
				holds.Request()
				holds.Run(ctx)
			}))
	}
	if deps.Extensions, err = set.apiDeps(); err != nil {
		return err
	}
	if b := a.storageHeadroomBannerSource(); b != nil {
		deps.Extensions.Banners = append(deps.Extensions.Banners, b)
	}
	if set.state.Load() != nil {
		deps.Extensions.CountLimits = countLimitsView{a.countLimits()}
	}
	deps.Extensions.Dynamic = set.routes
	// An entry is offered only for a declared source.
	if set.accounts.Declared() {
		red, err := newSignInRedeemer(a.store, master)
		if err != nil {
			return err
		}
		for _, o := range set.accounts.Entries() {
			deps.Extensions.SignIns = append(deps.Extensions.SignIns,
				api.SignInOption{Source: o.Source, Label: o.Label, Icon: o.Icon, Start: o.Start, Module: o.Module})
		}
		deps.Extensions.SignInOnPage = set.accounts.OnPage
		deps.Extensions.Accounts = red
		deps.Extensions.Finish = &set.finish
	}
	a.ext = set
	if limiter := set.platform; limiter != nil {
		// A node that joins is growth (ADR 0131): under a limit that refuses
		// growth, the first connection of a node that never joined is
		// refused with the limit's code; joined nodes keep reconnecting.
		a.hub.SetJoinRefusal(func() *messages.ProductError { return limiter.PlatformLimit().Refusal() })
	}
	// The counter reads the limits through a.ext: it counts only once the
	// set is the app's.
	set.startCountLimits(a)
	return nil
}

// apiDeps is what the API gets from the modules: their routes, banners and
// the feature gate over the features the modules declared and those the
// installed plugin packages declare now, and the build's edition for
// the console manifest. Without modules it changes no route.
func (set *extensionSet) apiDeps() (api.ExtensionDeps, error) {
	gate, err := featuregate.NewWithDynamic(set.features, set.source, set.dynamic)
	if err != nil {
		return api.ExtensionDeps{}, err
	}
	deps := api.ExtensionDeps{Extensions: set.apis, Features: gate, Banners: set.banners, Edition: version.Edition, Plugins: set.plugins,
		Platform: set.platform, PlatformOwner: set.platformBy}
	// Pushed state answers the action restrictions the modules push, and
	// learns which actions the compiled extensions' routes take.
	if state := set.state.Load(); state != nil {
		deps.Restrictions, deps.RouteActions = state.ActionRestrictions, state.SetExtensionActions
		deps.TenantCapacity = func() *store.TenantLimit { return tenantLimit(state.TenantCapacity()) }
	}
	return deps, nil
}

// moduleService is a module's Service as a worker in its declared placement:
// it runs on its worker context and logs an error it stops with while that
// context is still live.
func moduleService(a *App, name string, svc Service) leaderterm.Worker {
	where, reason := svc.Placement()
	var handover leaderterm.Handover
	if h, ok := svc.(LeaderHandover); ok {
		handover = h.Handover()
	}
	return leaderterm.Worker{Name: "extension_" + name, Placement: where, Reason: reason, Handover: handover, Run: func(ctx context.Context) {
		if err := svc.Run(ctx); err != nil && ctx.Err() == nil {
			a.log.Error("extension service stopped", "module", name, "err", err)
		}
	}}
}

// signInRedeemer is the API's view of the sign-in tickets: the store's
// redemption, and the keys the browser-binding handles and the refusal
// cookies are made with (from the master key, so every member of a cluster
// derives the same, each for its own purpose).
type signInRedeemer struct {
	st      *store.Store
	key     []byte
	refusal []byte
}

// newSignInRedeemer derives the redeemer's keys from the master key, each
// under its own purpose: a refusal cookie is never signed with the key the
// binding handles are made with.
func newSignInRedeemer(st *store.Store, master string) (signInRedeemer, error) {
	binding, err := hkdf.Key(sha256.New, []byte(master), nil, "gpuworks sign-in binding", 32)
	if err != nil {
		return signInRedeemer{}, err
	}
	refusal, err := hkdf.Key(sha256.New, []byte(master), nil, "gpuworks sign-in refusal", 32)
	if err != nil {
		return signInRedeemer{}, err
	}
	return signInRedeemer{st: st, key: binding, refusal: refusal}, nil
}

func (r signInRedeemer) RedeemSignInTicket(ticket, source, handle string) (*store.User, error) {
	return r.st.RedeemSignInTicket(ticket, source, handle)
}

func (r signInRedeemer) DiscardSignInTicket(ticket string) error {
	return r.st.DiscardSignInTicket(ticket)
}

func (r signInRedeemer) BindingKey() []byte { return r.key }

func (r signInRedeemer) RefusalKey() []byte { return r.refusal }

// tenantLimit is pushed state's tenant capacity as the store judges a
// creation against it; nil limits nothing.
func tenantLimit(c *pushstate.TenantCapacity) *store.TenantLimit {
	if c == nil {
		return nil
	}
	return &store.TenantLimit{Max: c.Max, Refuse: c.Refuse, NotRead: c.NotRead}
}

// ActionRestrictions are the action restrictions pushed state holds now
// (ADR 0101 decision 5), which every management request and every /v1
// batch request reads once: one atomic load. Nil before the extensions
// started or while no row is in force. Contract tests measure the check
// against it.
func (a *App) ActionRestrictions() *auth.ActionRestrictions {
	if a.ext == nil {
		return nil
	}
	if state := a.ext.state.Load(); state != nil {
		return state.ActionRestrictions()
	}
	return nil
}
