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
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/holdpass"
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
	// platform limits the whole server, registered by platformBy.
	platform   api.PlatformLimiter
	platformBy string
	holders    int
	holds      *holdpass.Runner
	services   []func(context.Context)
	closed     bool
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
	set := &extensionSet{holds: holdpass.NewScoped(applySchedulingHolds(a.store), a.log.With("component", "scheduling_holds"), holdPassFloor),
		accounts: accounts.NewRegistry(accountStore{a.store}, cfg.AuthExternalProvision, a.log.With("component", "accounts"))}
	set.recovery = store.NewRecoveryCounts(store.RecoveryRule{Count: planning.RecoverableByNode, Attempts: a.ctrl.Retries().MaxAttempts, Returned: a.ctrl.Retries().ReturnedRanks}, store.NodeWorkMaxAge)
	set.work = store.NewNodeWorkWatch(a.store, a.log.With("component", "node_work"), store.NodeWorkFloor, store.NodeWorkMaxAge, set.recovery)
	set.services = append(set.services, set.work.Run)
	section := serverconfig.File{Extensions: cfg.Sections}
	plugins := &pluginsModule{cfg: cfg, st: a.store}
	for _, m := range append(slices.Clip(cfg.Extensions.Modules), Module(plugins)) {
		name := m.Name()
		if svc, ok := m.(Service); ok {
			set.services = append(set.services, moduleService(a, name, svc))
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
		set.services = append(set.services, set.holds.Run)
	}
	if deps.Extensions, err = set.apiDeps(); err != nil {
		return err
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
		deps.Extensions.Accounts = red
		deps.Extensions.Finish = &set.finish
	}
	a.ext = set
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
	return api.ExtensionDeps{Extensions: set.apis, Features: gate, Banners: set.banners, Edition: version.Edition, Plugins: set.plugins,
		Platform: set.platform, PlatformOwner: set.platformBy}, nil
}

// moduleService runs a module's Service on Run's context and logs an error it
// stops with while the server is still running.
func moduleService(a *App, name string, svc Service) func(context.Context) {
	return func(ctx context.Context) {
		if err := svc.Run(ctx); err != nil && ctx.Err() == nil {
			a.log.Error("extension service stopped", "module", name, "err", err)
		}
	}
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
