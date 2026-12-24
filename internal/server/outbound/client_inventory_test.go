package outbound

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// clientSites are the places in the server's non-test sources that build an
// HTTP client or transport, or send with net/http's own (an http.Client or
// http.Transport literal, http.DefaultClient, http.DefaultTransport,
// http.Get, http.Head, http.Post, http.PostForm), keyed by file (relative to
// internal/server) and the function or package-level declaration they are
// in: "app/app.go:New", "distribution/client.go:var defaultHTTPClient".
func clientSites(t *testing.T) map[string][]string {
	t.Helper()
	sites := map[string][]string{}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if name == "testdata" || name == "node_modules" || name == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("..", path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for _, decl := range file.Decls {
			where := declName(decl)
			ast.Inspect(decl, func(n ast.Node) bool {
				if what := clientSite(n); what != "" {
					key := rel + ":" + where
					sites[key] = append(sites[key], fset.Position(n.Pos()).String()+" "+what)
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return sites
}

// declName names a declaration as clientSites keys it: a function by its
// receiver type and name, a package-level variable by its first name.
func declName(decl ast.Decl) string {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Recv == nil || len(d.Recv.List) == 0 {
			return d.Name.Name
		}
		recv := d.Recv.List[0].Type
		if star, ok := recv.(*ast.StarExpr); ok {
			recv = star.X
		}
		if index, ok := recv.(*ast.IndexExpr); ok {
			recv = index.X
		}
		if id, ok := recv.(*ast.Ident); ok {
			return id.Name + "." + d.Name.Name
		}
		return d.Name.Name
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			if v, ok := spec.(*ast.ValueSpec); ok && len(v.Names) > 0 {
				return d.Tok.String() + " " + v.Names[0].Name
			}
		}
		return d.Tok.String()
	}
	return ""
}

// clientSite reports what n builds or sends with, or "" when it is none of
// the forms clientSites looks for.
func clientSite(n ast.Node) string {
	switch e := n.(type) {
	case *ast.CompositeLit:
		if sel, ok := e.Type.(*ast.SelectorExpr); ok && isIdent(sel.X, "http") && (sel.Sel.Name == "Client" || sel.Sel.Name == "Transport") {
			return "http." + sel.Sel.Name + "{}"
		}
	case *ast.SelectorExpr:
		if isIdent(e.X, "http") {
			switch e.Sel.Name {
			case "DefaultClient", "DefaultTransport", "Get", "Head", "Post", "PostForm":
				return "http." + e.Sel.Name
			}
		}
	}
	return ""
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// TestEveryClientTheServerBuildsIsListed holds the claim that every outbound
// call that is not a read is marked on the request's write ledger before it
// is sent (ADR 0147 decision 3 B) as the server's clients grow: each place
// that builds an HTTP client or transport is in clientInventory, with why it
// keeps the claim. A new one fails here until it is listed; a listed one
// that is gone fails until its line is removed.
func TestEveryClientTheServerBuildsIsListed(t *testing.T) {
	sites := clientSites(t)
	var unlisted, gone []string
	for key, at := range sites {
		if clientInventory[key] == "" {
			unlisted = append(unlisted, key+" ("+strings.Join(at, "; ")+")")
		}
	}
	for key := range clientInventory {
		if _, ok := sites[key]; !ok {
			gone = append(gone, key)
		}
	}
	sort.Strings(unlisted)
	sort.Strings(gone)
	for _, key := range unlisted {
		t.Errorf("%s builds an HTTP client or transport and is not in clientInventory: wrap its transport (SafeTransport, rpccontext.MarkingTransport, or rpccontext.MarkRequest before each send) or say why it need not be marked", key)
	}
	for _, key := range gone {
		t.Errorf("clientInventory lists %s, which no longer builds a client: remove its line", key)
	}
}

// clientInventory is every place clientSites finds, with why its sends keep
// the claim that every outbound call that is not a read is marked on the
// request's write ledger before it is sent (ADR 0147 decision 3 B). "marked"
// is a transport that marks (SafeTransport from Transport,
// TransportWithPrivateHosts or TransportWithRoute; rpccontext.MarkingTransport)
// or rpccontext.MarkRequest before each send; "reads" sends only GET or HEAD;
// the rest are not a request's writes: background work, the data plane, or
// traffic between the cluster's own members.
var clientInventory = map[string]string{
	"accessaddress/checker.go:Checker.fetchOneProof":                        "reads: GET of /api/v1/entry-proof through the candidate access address",
	"aihelper/client.go:NewClient":                                          "marked: over Transport or TransportWithPrivateHosts",
	"aihelper/client.go:NewClientRouted":                                    "marked: over TransportWithRoute",
	"api/benchmark_origin.go:apiHandlers.probeBenchmarkFromServer":          "marked: over the handlers' outboundTransport",
	"api/benchmarks.go:apiHandlers.listBenchmarkModels":                     "marked: over the handlers' outboundTransport",
	"api/benchmarks.go:apiHandlers.probeExternalBenchmark":                  "marked: over the handlers' outboundTransport",
	"api/deployments_usecase.go:apiHandlers.storeDeploymentDeps":            "marked: over the handlers' outboundTransport",
	"api/model_catalog.go:apiHandlers.modelCatalog":                         "marked: over the handlers' outboundTransport",
	"api/model_url_register.go:apiHandlers.previewURLModel":                 "marked: over the handlers' outboundTransport, through MetadataClient",
	"api/model_url_register.go:apiHandlers.registerURLModel":                "marked: over the handlers' outboundTransport, through MetadataClient",
	"api/pull_credentials.go:apiHandlers.testCredential":                    "marked: over the handlers' outboundTransport",
	"app/admin_session_dqlite.go:RequestLocalAdminSession":                  "local cli: calls the local member's Unix admin-session socket from the root CLI command, outside any HTTP request handler",
	"app/app.go:assembleBusiness":                                           "marked: the metadata client over TransportWithPrivateHosts",
	"app/cluster_backup_obs_linux.go:memberObsSnapshotClient":               "members: pulls read-only observability SQLite snapshots from another cluster member during cluster-backup, outside any HTTP request handler",
	"app/image_catalog.go:outsideSources":                                   "marked: the community browser and the distribution channel over TransportWithPrivateHosts",
	"app/member_agent_relay.go:memberAgentRelay.attach":                     "members: relays an agent's session to the leading member; no request's write",
	"app/member_forward.go:memberForward.proxyTo":                           "members: forwards the client's request to the leading member, whose router keeps that request's ledger; the forwarder's refusals come before it",
	"app/status_business_observation.go:observeBusinessRefusal":             "reads: GET of a member's readiness",
	"app/status_quorum.go:probeMaterialHTTPS":                               "reads: GET of a member's material endpoint",
	"benchexec/client.go:Executor.httpClient":                               "data plane: a benchmark run's load against the inference endpoint, sent by the run's executor, not by a request",
	"benchexec/term.go:New":                                                 "data plane: the default transport of a benchmark run's load",
	"cli/community.go:communityCommand":                                     "reads: the operator's export command only sends GET for the copy and the original artifact, without redirects",
	"distribution/client.go:NewHTTPClient":                                  "reads: GET and HEAD only (TestClientsWithoutAMarkingTransportSendOnlyReads)",
	"distribution/client.go:var defaultHTTPClient":                          "reads: GET and HEAD only (TestClientsWithoutAMarkingTransportSendOnlyReads)",
	"enrollment/client.go:NewClient":                                        "members: enrollment and certificate calls between members from background work (discovery, revocation delivery, renewal)",
	"experiencelaunch/launcher.go:Launcher.answers":                         "reads: GET of a local health endpoint",
	"expose/cloudflared/fetch.go:DefaultClient":                             "reads: GET of the connector's package and metadata",
	"expose/metrics.go:fetchMetricsConfig":                                  "reads: GET of the local connector's configuration",
	"expose/probe.go:NewProber":                                             "reads: GET of an exposed address",
	"imagecatalog/archive/archiveurl.go:HTTPClient":                         "reads: HEAD and GET of an operator-supplied archive URL",
	"imagecatalog/archive/archiveurl.go:StreamHTTPClient":                   "reads: GET of an operator-supplied archive's body",
	"imagecatalog/community/browse.go:NewBrowser":                           "reads: GET of a registry's tags; the server hands it a marked transport (app/image_catalog.go)",
	"kubeapply/kubeconfig.go:NewClient":                                     "marked: over rpccontext.MarkingTransport",
	"marketplace/trust.go:catalogClient":                                    "marked: Hub discovery and catalog requests use SafeTransport and reject redirects. Offline mode has no HTTP client",
	"materials/material_peer_client.go:MemberMaterialClient":                "members: replicates materials between the cluster's members; a request that stores one answers for its own outcome",
	"materials/material_stream_fetch.go:MemberMaterialStreamClient":         "members: streams material bytes via GET from another cluster member; read-only",
	"modelmeta/logo_files.go:LogoFiles.Download":                            "marked: over the transport it is given, the handlers' outboundTransport",
	"modelmeta/modelmeta.go:getWith":                                        "reads: GET and HEAD only (TestClientsWithoutAMarkingTransportSendOnlyReads)",
	"modelmeta/modelmeta.go:withLogins":                                     "reads: GET and HEAD only (TestClientsWithoutAMarkingTransportSendOnlyReads)",
	"modelmeta/token.go:CheckHubToken":                                      "reads: GET and HEAD only (TestClientsWithoutAMarkingTransportSendOnlyReads)",
	"outbound/metadata.go:MetadataClient":                                   "reads: its transport refuses any request but a GET or HEAD without a body",
	"outbound/transport.go:routedTransport":                                 "marked: the transport under SafeTransport, which marks before it sends",
	"provider/aliyun/client.go:newClient":                                   "marked: rpccontext.MarkRequest before its one send",
	"provider/autodl/autodl.go:New":                                         "marked: rpccontext.MarkRequest before each of its sends",
	"provider/compshare/compshare.go:New":                                   "marked: rpccontext.MarkRequest before its one send",
	"provider/digitalocean/client.go:newHTTPClient":                         "marked: rpccontext.MarkRequest before its one send",
	"provider/runpod/runpod.go:New":                                         "marked: rpccontext.MarkRequest before its one send",
	"provider/testconn/network.go:Runner.httpClient":                        "reads: GET for the clock skew",
	"provider/vast/vast.go:New":                                             "marked: rpccontext.MarkRequest before its one send",
	"provider/zstack/cloud/apiclient/client.go:newClientWithPolicy":         "marked: rpccontext.MarkRequest before its one send",
	"provider/zstack/cloud/apiclient/client_connection.go:requestUsesProxy": "marked: the proxy decision of the client that marks before its one send",
	"proxy/pd_bootstrap.go:Proxy.bootstrapEngineID":                         "reads: GET of an engine's identity",
	"proxy/proxy.go:New":                                                    "data plane: the gateway's inference traffic, outside the management API's ledgers",
	"selfinstall/deps.go:Deps.client":                                       "reads: downloads of the server's dependencies at install",
	"selfinstall/deps.go:NewDeps":                                           "reads: downloads of the server's dependencies at install",
	"selfinstall/health.go:probeHealth":                                     "reads: GET of the installed server's health",
	"traceexport/traceexport.go:Options.withDefaults":                       "marked: over Transport or TransportWithPrivateHosts",
	"usagereport/send.go:Sender.client":                                     "background: the daily usage report, sent on the server's own schedule, not by a request",
}
