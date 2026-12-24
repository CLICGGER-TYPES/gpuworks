package app

import (
	"fmt"
	"go/ast"
	"strings"
	"testing"
)

// sharedServiceKind classifies how a shared service or dual-use component
// constructed during server assembly interacts with the replicated store:
// sharedTerm (leader state on App.termStore), sharedMemberFact (member-owned
// facts), sharedAPIMember (API half on member store), sharedReadOnly (no
// writes), or sharedUnfencedLeader (leader state still on member store,
// counted by leader_workers_on_member_store).
type sharedServiceKind uint8

const (
	sharedUnclassified sharedServiceKind = iota
	sharedTerm
	sharedMemberFact
	sharedAPIMember
	sharedReadOnly
	sharedUnfencedLeader
)

type sharedServiceEntry struct {
	kind   sharedServiceKind
	reason string
}

func sharedTermView() sharedServiceEntry { return sharedServiceEntry{kind: sharedTerm} }
func memberFact(why string) sharedServiceEntry {
	return sharedServiceEntry{kind: sharedMemberFact, reason: why}
}
func apiMemberStore(why string) sharedServiceEntry {
	return sharedServiceEntry{kind: sharedAPIMember, reason: why}
}
func readOnlyStore(why string) sharedServiceEntry {
	return sharedServiceEntry{kind: sharedReadOnly, reason: why}
}

// sharedMemberStore marks a shared service writing leader business state on the
// member store rather than App.termStore. Kept unused in production entries;
// any entry using sharedMemberStore(...) in sharedServiceStores is counted by
// the leader_workers_on_member_store architecture budget.
func sharedMemberStore(why string) sharedServiceEntry {
	return sharedServiceEntry{kind: sharedUnfencedLeader, reason: why}
}

func (e sharedServiceEntry) expectTermStore() bool { return e.kind == sharedTerm }

// sharedServiceStores registers every shared service and dual-use component
// wired in assembleBusiness (and its helper constructors) that holds a store
// or a store-backed provider/network service (GWKS-1022, GWKS-1221).
//
// Each key identifies a construction site in package app:
//   - <func>.<role> when a constructor receives both member and term stores
//     (or splits worker and API halves).
//   - <func> / <type> when it receives one store handle.
var sharedServiceStores = map[string]sharedServiceEntry{
	// Shared infrastructure & dual-use services explicitly audited in GWKS-1022.
	"newPolicyHub":                memberFact("agent sessions terminated on this member persist handshake/heartbeat/status reports and image/peer transfer actions without a leadership term; leader-only server_dial_redial reads via a.termStore"),
	"provider.NewService.api":     apiMemberStore("API half of provider service (CRUD, manual sync/install/precheck, Recovery.Trigger) writes on member store without a leadership term"),
	"provider.NewService.worker":  sharedTermView(),
	"storeplane.New":              memberFact("every member's inference gateway reads routing snapshots and records its own SetNodeServingForward reachability observation"),
	"countLimits":                 readOnlyStore("every member runs CountLimitUsage to judge local deployment API writes; it only reads the store"),
	"api.GatewayCredentialCheck":  sharedTermView(),
	"batchModels":                 readOnlyStore("Lookup and List only read deployments, instances, models and list snapshots for batch API validation and executor model-stopped checks"),
	"opsStats.tokens":             memberFact("each member writes its own process's metering_writers row (FlushTokenUsage/FlushStats) with a monotonic idempotency stamp; usage_rollup pre-rollup flushes run on the term ctx and termEndFlush bounds its final write with termFinalWriteFor"),
	"opsStats.member":             memberFact("every member reads local analytics/retention, imports its own legacy local stats.db once under a persistent importID, and saves replicated data retention settings"),
	"opsStats.term":               sharedTermView(),
	"schedactivity.Service.read":  readOnlyStore("API reads of scheduling activity use the member store"),
	"schedactivity.Service.write": sharedTermView(),

	// Dual-use components split into worker (term view) and API (member store) halves (GWKS-1221).
	"controller.New":               sharedTermView(),
	"controller.WithNetworks":      sharedTermView(),
	"controller.WithLaunchGates":   sharedTermView(),
	"ModelTransfers.WithAPI":       apiMemberStore("operator model transfer APIs (Sync, Probe, Cancel, Copy, RetryCacheCopy) write desired transfer rows on the member store and member networks"),
	"newImprovementProgram.api":    apiMemberStore("UsageReport (Status, SetEnabled, Preview) and Notices (List, MarkRead, API Refresh) serve API reads and writes on the member store"),
	"newImprovementProgram.worker": sharedTermView(),
	"newCardHealth":                sharedTermView(),
	"newAgentUpgrades.api":         apiMemberStore("Agent upgrade APIs (Fleet, Preview, Create, UpgradeNode, Get, List, Items, Stop, ContinuePreview, Release, BeginServerUpgrade, DownloadBinary) use the member store"),
	"newAgentUpgrades.worker":      sharedTermView(),
	"recovery.New":                 sharedTermView(),
	"recovery.WithAPI":             apiMemberStore("manual Recovery.Trigger uses the member store and API provider service without a leadership term"),
	"batch.New":                    sharedTermView(),
	"batch.Config.APIRepo":         apiMemberStore("Batch v1 and console APIs (Upload/CreateFile, DeleteFile, CreateBatch, Cancel, reads) use the member store"),
	"newDiagnostics.scope":         readOnlyStore("API scope checks before starting a debug session or collection read the member store"),
	"newDiagnostics.term":          sharedTermView(),
	"configureServerSettings.api":  apiMemberStore("API access-address and server settings writes run on the member store"),
	"configureServerSettings.term": sharedTermView(),
	"pluginsModule.member":         apiMemberStore("API and member-local plugin metadata/install operations use the member store"),
	"pluginsModule.term":           sharedTermView(),
	"applySchedulingHolds":         sharedTermView(),

	// Remaining leader-only services on term view.
	"network.New.worker":         sharedTermView(),
	"healthcheck.New":            sharedTermView(),
	"newSlurmSweep":              sharedTermView(),
	"newBenchmarkExecutor":       sharedTermView(),
	"planning.Scaling.worker":    sharedTermView(),
	"wireAccessAddressConverger": sharedTermView(),

	// Remaining member/API/read-only services wired in assembleBusiness.
	"network.New.api":                    apiMemberStore("API network/attachment CRUD writes and hub/gateway read-only catalog lookups use the member store without a leadership term"),
	"clusterServerSettings":              apiMemberStore("every member follows replicated server.yaml settings and API writes them on the member store"),
	"obs.SetDeploymentResolver":          readOnlyStore("every member's metrics ingest resolves instance UUID to deployment ID read-only"),
	"newAgentBenchmarkDetailSink":        memberFact("persists benchmark detail files reported over agent sessions held by this member"),
	"newAIService":                       apiMemberStore("AI assistant configuration and chat APIs run on the member store"),
	"deployment.NewListsWithConnections": readOnlyStore("shared deployment and instance list snapshot only reads the store"),
	"priorityClassExists":                readOnlyStore("batch create API checks priority class existence read-only"),
	"newMonitorAPIServiceOn":             readOnlyStore("monitor API service only reads the store"),
	"newRequestSource":                   readOnlyStore("monitor request source only reads the store"),
	"outsideSources":                     readOnlyStore("outbound transport and update channel config only reads settings"),
	"a.configuredMarketplace":            apiMemberStore("marketplace imports and confirmations use the member store for API writes; background catalog sync only runs on standalone servers"),
	"planning.ControlPlaneNetwork":       readOnlyStore("model metadata outbound transport reads proxy settings read-only"),
	"newNodeDoctor":                      apiMemberStore("API node doctor runs diagnostics and records checks on the member store"),
	"planning.ModelLogins":               readOnlyStore("model metadata fetch reads stored registry credentials read-only"),
	"webterm.New":                        apiMemberStore("API web terminal audits sessions on the member store"),
	"newAnalyticsAPI":                    apiMemberStore("API usage analytics reads and retention updates run on the member store"),
	"catalogTemplates":                   apiMemberStore("API catalog template operations run on the member store"),
}

func sharedServiceProblem(name string, entry sharedServiceEntry, ok bool) string {
	switch {
	case !ok:
		return fmt.Sprintf("shared service %s has no entry in sharedServiceStores: declare it as sharedTermView(), memberFact(why), apiMemberStore(why), readOnlyStore(why), or sharedMemberStore(why)", name)
	case entry.kind == sharedUnclassified:
		return fmt.Sprintf("shared service %s has an unclassified entry", name)
	case entry.kind != sharedTerm && strings.TrimSpace(entry.reason) == "":
		return fmt.Sprintf("shared service %s must state a non-empty reason", name)
	}
	return ""
}

// TestASharedServiceEntryNeedsAReason verifies the classification rules on
// sharedServiceStores entries (including the unfenced leader-state form
// tracked by leader_workers_on_member_store).
func TestASharedServiceEntryNeedsAReason(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry sharedServiceEntry
		ok    bool
		fails bool
	}{
		{"term view", sharedTermView(), true, false},
		{"member fact with reason", memberFact("persists local member sessions"), true, false},
		{"member fact blank", memberFact(" \t"), true, true},
		{"api member store with reason", apiMemberStore("operator API writes"), true, false},
		{"api member store blank", apiMemberStore(""), true, true},
		{"read only with reason", readOnlyStore("read-only lookup"), true, false},
		{"read only blank", readOnlyStore("  "), true, true},
		{"unfenced leader with reason", sharedMemberStore("temporary migration"), true, false},
		{"unfenced leader blank", sharedMemberStore(""), true, true},
		{"missing entry", sharedServiceEntry{}, false, true},
	} {
		if got := sharedServiceProblem("svc", tc.entry, tc.ok); (got != "") != tc.fails {
			t.Errorf("%s: problem %q, want failing %v", tc.name, got, tc.fails)
		}
	}
}

// discoveredStoreSite is one store- or provider-taking construction site found
// in package app's assembly functions.
type discoveredStoreSite struct {
	name     string
	usesTerm bool
	exprText string
}

// TestEverySharedServiceWriteIsRegistered parses package app's assembly code
// and checks that:
//
//  1. Every shared service or dual-use component constructed with st, a.store,
//     a.termStore, provSvc, or termProvSvc is registered in sharedServiceStores
//     with a valid classification and reason.
//
//  2. No stale entries remain in sharedServiceStores.
//
//  3. Every entry declared sharedTermView() is actually wired on the term view
//     (a.termStore, termProvSvc, or termNetworks), never on st/a.store/provSvc.
//
//  4. Every entry declared apiMemberStore(...) is wired on the member store
//     (st/a.store/provSvc), never on a.termStore/termProvSvc.
//
//     go test ./internal/server/app -count=1 -run '^TestEverySharedServiceWriteIsRegistered$'
func TestEverySharedServiceWriteIsRegistered(t *testing.T) {
	files := parseAppFiles(t)

	discovered := map[string]discoveredStoreSite{}
	record := func(name string, usesTerm bool, expr string) {
		if prev, dup := discovered[name]; dup {
			t.Errorf("shared service site %s discovered twice (%s and %s)", name, prev.exprText, expr)
			return
		}
		discovered[name] = discoveredStoreSite{name: name, usesTerm: usesTerm, exprText: expr}
	}

	// 1. Walk assembleBusiness in app.go so any newly added service taking st,
	// a.store, a.termStore, provSvc, or termProvSvc is automatically caught.
	assemble := findFunc(t, files, "", "assembleBusiness")
	inspectAssembleBusiness(t, assemble, record)

	// 2. Check helper constructors outside assembleBusiness that wire shared
	// services directly onto a.store / st / a.termStore.
	inspectHelperConstructors(t, files, record)

	// 3. Validate 1-to-1 registration and store-handle polarity.
	for name, site := range discovered {
		entry, ok := sharedServiceStores[name]
		if problem := sharedServiceProblem(name, entry, ok); problem != "" {
			t.Error(problem)
			continue
		}
		if entry.expectTermStore() && !site.usesTerm {
			t.Errorf("shared service %s is declared sharedTermView() but is wired with %s instead of the term view", name, site.exprText)
		}
		if entry.kind == sharedAPIMember && site.usesTerm {
			t.Errorf("shared service %s is declared apiMemberStore(...) but is wired with %s (term view); API paths must use the member store", name, site.exprText)
		}
	}
	for name := range sharedServiceStores {
		if _, ok := discovered[name]; !ok {
			t.Errorf("sharedServiceStores lists %s, which was not found in package app assembly", name)
		}
	}
}

func parseAppFiles(t *testing.T) map[string]*ast.File {
	t.Helper()
	files, _ := appSources(t)
	out := make(map[string]*ast.File, len(files))
	for _, f := range files {
		out[f.Name.Name+fmt.Sprintf("_%p", f)] = f
	}
	return out
}

func findFunc(t *testing.T, files map[string]*ast.File, recvType, name string) *ast.FuncDecl {
	t.Helper()
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Name.Name != name {
				continue
			}
			if recvType == "" && fn.Recv == nil {
				return fn
			}
			if recvType != "" && fn.Recv != nil && len(fn.Recv.List) == 1 {
				if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok && isIdent(star.X, recvType) {
					return fn
				}
			}
		}
	}
	t.Fatalf("function %s.%s not found in package app", recvType, name)
	return nil
}

// storeHandleKind reports whether expr is a member store/provider handle, a
// term store/provider handle, or neither.
func storeHandleKind(e ast.Expr) (isHandle bool, isTerm bool, text string) {
	switch x := e.(type) {
	case *ast.Ident:
		switch x.Name {
		case "st", "provSvc", "networks":
			return true, false, x.Name
		case "termProvSvc", "termNetworks":
			return true, true, x.Name
		}
	case *ast.SelectorExpr:
		if isSelector(x, "a", "store") {
			return true, false, "a.store"
		}
		if isSelector(x, "a", "termStore") {
			return true, true, "a.termStore"
		}
	case *ast.CallExpr:
		if len(x.Args) == 0 {
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && strings.HasSuffix(sel.Sel.Name, "Repo") {
				if isH, isT, txt := storeHandleKind(sel.X); isH {
					return true, isT, txt + "." + sel.Sel.Name + "()"
				}
			}
		}
	}
	return false, false, ""
}

// oneTimeAssemblyCalls are startup-only calls or plumbing on st/provSvc in
// assembleBusiness that do not construct a long-lived shared service.
var oneTimeAssemblyCalls = map[string]bool{
	"st.WithTermContext":                true,
	"st.EnableFleetNodeSnapshot":        true,
	"applyAssemblyState":                true,
	"catalogPackages.PruneUnreferenced": true,
	"st.SetSecretbox":                   true,
	"st.CarryOverNetworkProxies":        true,
	"ensurePlatformSSHKey":              true,
	"warnUnmanagedStoragePaths":         true,
	"newServerSettings":                 true, // receives st.SnapshotTo only
	"provSvc.SetDataDir":                true,
	"provSvc.SetAgentBinaryReader":      true,
	"termProvSvc.SetAgentBinaryReader":  true,
	"provSvc.ConfigureDrivers":          true,
	"termProvSvc.ConfigureDrivers":      true,
	"a.setupLegacyProviderHostKeys":     true,
	"st.InstanceByUUID":                 true, // inside obs.SetDeploymentResolver closure
	"a.settings.SetUsageReport":         true,
}

func exprCallee(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			return id.Name + "." + x.Sel.Name
		}
		if call, ok := x.X.(*ast.CallExpr); ok {
			return exprCallee(call.Fun) + "." + x.Sel.Name
		}
		return x.Sel.Name
	}
	return ""
}

func recordPair(record func(string, bool, string), args []ast.Expr, idxA int, nameA string, idxB int, nameB string) {
	_, termA, textA := storeHandleKind(args[idxA])
	_, termB, textB := storeHandleKind(args[idxB])
	record(nameA, termA, textA)
	record(nameB, termB, textB)
}

func inspectAssembleBusiness(t *testing.T, fn *ast.FuncDecl, record func(name string, usesTerm bool, expr string)) {
	t.Helper()
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			callee := exprCallee(node.Fun)
			if oneTimeAssemblyCalls[callee] {
				return true
			}
			switch callee {
			case "network.New":
				_, isTerm, text := storeHandleKind(node.Args[0])
				if isTerm {
					record("network.New.worker", true, text)
				} else {
					record("network.New.api", false, text)
				}
				return false
			case "provider.NewService":
				_, isTerm, text := storeHandleKind(node.Args[0])
				record("provider.NewService.api", isTerm, text)
				return false
			case "provSvc.WithStore":
				_, isTerm, text := storeHandleKind(node.Args[0])
				record("provider.NewService.worker", isTerm, text)
				return false
			case "newDiagnostics":
				recordPair(record, node.Args, 1, "newDiagnostics.scope", 2, "newDiagnostics.term")
				return false
			case "obs.SetDeploymentResolver":
				hasTerm, text := findStoreInNode(node)
				record("obs.SetDeploymentResolver", hasTerm, text)
				return false
			case "healthcheck.New":
				hasTerm, text := findStoreInNode(node.Args[0])
				record("healthcheck.New", hasTerm, text)
				return false
			case "batch.New":
				hasTerm, text := findStoreInNode(node.Args[0])
				record("batch.New", hasTerm, text)
				if len(node.Args) >= 3 {
					inspectBatchConfig(t, node.Args[2], record)
				}
				return false
			case "a.configureServerSettings":
				recordPair(record, node.Args, 0, "configureServerSettings.api", 3, "configureServerSettings.term")
				return false
			case "newImprovementProgram":
				recordPair(record, node.Args, 0, "newImprovementProgram.api", 1, "newImprovementProgram.worker")
				return false
			case "newAgentUpgrades":
				recordPair(record, node.Args, 0, "newAgentUpgrades.api", 1, "newAgentUpgrades.worker")
				return false
			case "recovery.New.WithAPI":
				// Outer call is .WithAPI(st.RecoveryRepo(), provSvc); inner is recovery.New(a.termStore.RecoveryRepo(), h, termProvSvc, ...).
				if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
					if inner, ok := sel.X.(*ast.CallExpr); ok {
						termSt, txtSt := findStoreInNode(inner.Args[0])
						_, termProv, txtProv := storeHandleKind(inner.Args[2])
						record("recovery.New", termSt && termProv, txtSt+","+txtProv)
					}
				}
				termSt, txtSt := findStoreInNode(node.Args[0])
				_, termProv, txtProv := storeHandleKind(node.Args[1])
				record("recovery.WithAPI", termSt || termProv, txtSt+","+txtProv)
				return false
			case "ctrl.Transfers.WithAPI":
				_, termSt, txtSt := storeHandleKind(node.Args[0])
				_, termNet, txtNet := storeHandleKind(node.Args[1])
				record("ModelTransfers.WithAPI", termSt || termNet, txtSt+","+txtNet)
				return false
			case "controller.New":
				_, isTerm, text := storeHandleKind(node.Args[0])
				record("controller.New", isTerm, text)
				// Also inspect nested controller.With* options (e.g. controller.WithNetworks).
				return true
			case "controller.WithLaunchGates":
				hasTerm, text := findStoreInNode(node.Args[0])
				record("controller.WithLaunchGates", hasTerm, text)
				return false
			case "newSlurmSweep":
				_, termSt, txtSt := storeHandleKind(node.Args[1])
				_, termProv, txtProv := storeHandleKind(node.Args[2])
				record("newSlurmSweep", termSt && termProv, txtSt+","+txtProv)
				return false
			case "newMonitorAPIServiceOn":
				_, termSt, txtSt := storeHandleKind(node.Args[1])
				record("newMonitorAPIServiceOn", termSt, txtSt)
				// Also visit nested newRequestSource(st, ...).
				return true
			case "newBenchmarkExecutor":
				_, termSt, txtSt := storeHandleKind(node.Args[0])
				record("newBenchmarkExecutor", termSt, txtSt)
				// Also visit nested api.GatewayCredentialCheck(...).
				return true
			case "outbound.TransportWithPrivateHosts", "modelmeta.FetchFrom", "h.SetBenchmarkDetailSink", "proxy.New":
				// Inspect nested arguments (ControlPlaneNetwork, ModelLogins, newAgentBenchmarkDetailSink, storeplane.New).
				return true
			}
			// Generic discovery: any other call in assembleBusiness passing st,
			// a.store, a.termStore, provSvc, or termProvSvc directly.
			for _, arg := range node.Args {
				if ok, isTerm, text := storeHandleKind(arg); ok {
					record(callee, isTerm, text)
					return false
				}
			}
		case *ast.CompositeLit:
			typeName := exprCallee(node.Type)
			switch typeName {
			case "catalogTemplates":
				hasTerm, text := findStoreInNode(node)
				record("catalogTemplates", hasTerm, text)
				return false
			case "planning.Scaling":
				hasTerm, text := findStoreInNode(node)
				record("planning.Scaling.worker", hasTerm, text)
				return false
			}
		}
		return true
	})
}

func inspectBatchConfig(t *testing.T, expr ast.Expr, record func(name string, usesTerm bool, expr string)) {
	t.Helper()
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		t.Fatal("batch.New config is not a composite literal")
	}
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "APIRepo":
			hasTerm, text := findStoreInNode(kv.Value)
			record("batch.Config.APIRepo", hasTerm, text)
		case "Models":
			hasTerm, text := findStoreInNode(kv.Value)
			record("batchModels", hasTerm, text)
		case "PriorityClasses":
			hasTerm, text := findStoreInNode(kv.Value)
			record("priorityClassExists", hasTerm, text)
		}
	}
}

func inspectHelperConstructors(t *testing.T, files map[string]*ast.File, record func(name string, usesTerm bool, expr string)) {
	t.Helper()
	// countLimits() in count_limits.go
	cl := findFunc(t, files, "App", "countLimits")
	hasTerm, text := findStoreInNode(cl.Body)
	record("countLimits", hasTerm, text)

	// opsstats.New(...) and newSchedulingActivity(...) in openRequestSinks (monitor_requests.go)
	// plus schedactivity.Service literal in schedactivity.go.
	openSinks := findFunc(t, files, "App", "openRequestSinks")
	ast.Inspect(openSinks.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if exprCallee(node.Fun) == "opsstats.New" && len(node.Args) == 1 {
				if lit, ok := node.Args[0].(*ast.CompositeLit); ok {
					for _, el := range lit.Elts {
						kv, ok := el.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						k, ok := kv.Key.(*ast.Ident)
						if !ok {
							continue
						}
						switch k.Name {
						case "Member":
							_, isTerm, txt := storeHandleKind(kv.Value)
							record("opsStats.member", isTerm, txt)
						case "Term":
							_, isTerm, txt := storeHandleKind(kv.Value)
							record("opsStats.term", isTerm, txt)
						case "Tokens":
							_, isTerm, txt := storeHandleKind(kv.Value)
							record("opsStats.tokens", isTerm, txt)
						}
					}
				}
				return false
			}
			if exprCallee(node.Fun) == "newSchedulingActivity" && len(node.Args) >= 2 {
				_, termRead, txtRead := storeHandleKind(node.Args[0])
				_, termWrite, txtWrite := storeHandleKind(node.Args[1])
				// Verify schedactivity.go maps arg 0 (st) -> Store and arg 1 (term) -> WriteStore.
				sched := findFunc(t, files, "", "newSchedulingActivity")
				ast.Inspect(sched.Body, func(sn ast.Node) bool {
					lit, ok := sn.(*ast.CompositeLit)
					if !ok || exprCallee(lit.Type) != "schedactivity.Service" {
						return true
					}
					for _, el := range lit.Elts {
						kv, ok := el.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						k, ok := kv.Key.(*ast.Ident)
						if !ok {
							continue
						}
						switch k.Name {
						case "Store":
							if isIdent(repoReceiver(kv.Value), "st") {
								record("schedactivity.Service.read", termRead, txtRead)
							} else {
								record("schedactivity.Service.read", isIdent(repoReceiver(kv.Value), "term") && termWrite, exprCallee(kv.Value))
							}
						case "WriteStore":
							if isIdent(repoReceiver(kv.Value), "term") {
								record("schedactivity.Service.write", termWrite, txtWrite)
							} else {
								record("schedactivity.Service.write", isIdent(repoReceiver(kv.Value), "st") && termRead, exprCallee(kv.Value))
							}
						}
					}
					return false
				})
				return false
			}
		}
		return true
	})

	// configureServerSettings -> wireAccessAddressConverger in access_address.go
	cfgSettings := findFunc(t, files, "App", "configureServerSettings")
	ast.Inspect(cfgSettings.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || exprCallee(call.Fun) != "a.wireAccessAddressConverger" {
			return true
		}
		_, isTerm, txt := storeHandleKind(call.Args[0])
		record("wireAccessAddressConverger", isTerm, txt)
		return false
	})

	// startExtensions in extension_start.go
	ext := findFunc(t, files, "", "startExtensions")
	ast.Inspect(ext.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if exprCallee(node.Fun) == "applySchedulingHolds" {
				_, isTerm, txt := storeHandleKind(node.Args[0])
				record("applySchedulingHolds", isTerm, txt)
			}
		case *ast.CompositeLit:
			if exprCallee(node.Type) == "pluginsModule" {
				for _, el := range node.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					k, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					if k.Name == "st" {
						_, isTerm, txt := storeHandleKind(kv.Value)
						record("pluginsModule.member", isTerm, txt)
					}
					if k.Name == "term" {
						_, isTerm, txt := storeHandleKind(kv.Value)
						record("pluginsModule.term", isTerm, txt)
					}
				}
			}
		}
		return true
	})
}

// repoReceiver strips a trailing .XxxRepo() adapter call, so st.FooRepo()
// is inspected as the store handle st it is built from.
func repoReceiver(e ast.Expr) ast.Expr {
	if call, ok := e.(*ast.CallExpr); ok && len(call.Args) == 0 {
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && strings.HasSuffix(sel.Sel.Name, "Repo") {
			return sel.X
		}
	}
	return e
}

func findStoreInNode(node ast.Node) (isTerm bool, text string) {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found {
			return false
		}
		if e, ok := n.(ast.Expr); ok {
			if okHandle, term, txt := storeHandleKind(e); okHandle {
				found = true
				isTerm = term
				text = txt
				return false
			}
		}
		return true
	})
	return isTerm, text
}
