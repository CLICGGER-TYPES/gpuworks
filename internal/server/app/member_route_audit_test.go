package app

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// memberProtocolRoutes are the routes between admitted members, and the member
// route's own calls, that leave no audit event: they answer a question or move
// a copy between members, and nobody's decision is made in them (ADR 0104,
// 2026-12-20 revision, item 5). Each says why. They count towards the budget
// audit_exempt_routes, and a new one needs its reason in
// scripts/arch-constraints.md.
var memberProtocolRoutes = map[string]string{
	// Questions, answered from memory, the member's own files or a read.
	"POST /_cluster/build":                  "answers which build the member runs",
	"POST /_cluster/diagnostics":            "answers with the member's own log and role records; the collection a client asks for is a route of the API",
	"POST /_cluster/generation":             "answers which generation the member's data is of",
	"POST /_cluster/materials":              "answers which files the member lacks",
	"POST /_cluster/member-route":           "answers what the member sees of its route to the leader",
	"POST /_cluster/members":                "answers the current members",
	"POST /_cluster/observability/snapshot": "streams a copy of the member's own observability database for a backup",
	"POST /_cluster/quorum-discovery":       "answers where a member that starts finds the others",
	"POST /_cluster/quorum-facts":           "answers what the member knows of the quorum",
	"POST /_cluster/storage-headroom":       "answers how much room the member's disk has",
	"POST /_cluster/storage-stalls":         "answers when the member's storage last stalled",
	"* /_cluster/x/*":                       "a question to a module of the member; what a module changes, it records itself",
	"* /_member/ask/*":                      "a question to a module of the member; what a module changes, it records itself",
	"* /_member/build":                      "answers which build the member runs",
	"* /_member/entry-addresses":            "answers which addresses the member holds, for a check a client asked for",
	"* /_member/reach":                      "a probe of the member route",
	"* /_member/stalls":                     "answers when the member's database last stalled",
	"* /_member/stream/diagnostics/*":       "streams a collection to the member whose client asked for it",

	// Copies between members of what the cluster already holds.
	"POST /_cluster/baseline":                                "a joining member reads the state it starts from; its admission has the event",
	"POST /_cluster/catalog-packages":                        "a member copies the list of installed packages",
	"POST /_cluster/catalog-packages/{digest}":               "a member copies an installed package",
	"POST /_cluster/material-manifests/{digest}/installed":   "a member asks another to check the files it installed",
	"POST /_cluster/material-manifests/{digest}/materialize": "a member asks another to install the copy it was sent",
	"POST /_cluster/material-manifests/{digest}/verify":      "a member asks another to check its copy",
	"POST /_cluster/material-replicas/batch":                 "a member reads several files it lacks",
	"POST /_cluster/material-replicas/{digest}":              "a member copies a file to another",
	"POST /_cluster/bootstrap-secrets":                       "an admitted member copies the cluster's own secrets; its admission has the event",
	"POST /_cluster/transport-authorization":                 "a member reads which members it may talk to",
	"POST /_cluster/transport-policy":                        "a member reads the transport policy",
	"* /_member/file/*":                                      "a member streams a file to the one that keeps it; the upload a client makes is a route of the API",
	"* /_member/obs-sync/*":                                  "members copy each other's observability data",
}

// mountedMemberRouters are the routers mounted on the member listener whose
// routes are found elsewhere.
var mountedMemberRouters = map[string]string{
	"joined_closed.go management":    "api.ClusterEnrollmentRouter, which the api package's coverage test walks",
	"enrollment_materials.go public": "the listener's outer handler, whose routes this test finds where they are registered",
}

// memberRouteProblems is what is wrong with the routes a scan found and the two
// lists.
func memberRouteProblems(scan *routeScan, pending []string, protocol, mounts map[string]string) []string {
	problems := slices.Clone(scan.problems)
	listed := map[string]int{}
	for _, route := range pending {
		listed[route]++
	}
	for route, why := range protocol {
		listed[route]++
		if strings.TrimSpace(why) == "" {
			problems = append(problems, route+" has no reason in memberProtocolRoutes")
		}
	}
	for route, where := range scan.routes {
		switch listed[route] {
		case 1:
		case 0:
			problems = append(problems, where+" registers "+route+", which is on no list: record its audit event (memberRoutesPending may not grow), or say in memberProtocolRoutes why it leaves none")
		default:
			problems = append(problems, route+" is listed more than once")
		}
	}
	for route := range listed {
		if scan.routes[route] == "" {
			problems = append(problems, route+" is listed, but nothing registers it")
		}
	}
	for mount, where := range scan.mounts {
		if mounts[mount] == "" {
			problems = append(problems, where+" mounts "+mount+", whose routes are not known here")
		}
	}
	sort.Strings(problems)
	return problems
}

// scanMemberRoutes reads the packages that register routes on the member
// listener, the member route and the local socket.
func scanMemberRoutes(t *testing.T) *routeScan {
	t.Helper()
	load := sourcesOnDisk(t)
	scan := newRouteScan(load)
	for _, dir := range []string{"app", "materials"} {
		scan.scan(t, dir, load(dir))
	}
	return scan
}

// Every route a member's listener, the member route or the local socket serves
// is pending or has a reason to leave no event. The test has no build tag and
// reads the sources, so it sees the files behind the dqlite tag too.
func TestMemberRouteSourcesAreClassified(t *testing.T) {
	scan := scanMemberRoutes(t)
	for _, problem := range memberRouteProblems(scan, memberRoutesPending, memberProtocolRoutes, mountedMemberRouters) {
		t.Error(problem)
	}
	for mount := range mountedMemberRouters {
		if scan.mounts[mount] == "" {
			t.Errorf("%s is listed as mounted, but is not", mount)
		}
	}
}

// Another package of the server that registers a route is not scanned: its
// routes belong to the api package's inventory, or it must be added above.
func TestNoOtherPackageRegistersRoutes(t *testing.T) {
	load := sourcesOnDisk(t)
	err := filepath.WalkDir("..", func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		dir, err := filepath.Rel("..", path)
		if err != nil {
			return err
		}
		switch dir = filepath.ToSlash(dir); {
		case dir == "api" || dir == "batch" || entry.Name() == "testdata" || dir == "webui/dist":
			// The api package's coverage test has these, and
			// TestPathsAreAnsweredOnlyWhereRoutesAreKnown any router apart.
			return filepath.SkipDir
		case dir == "app" || dir == "materials" || dir == ".":
			return nil
		}
		scan := newRouteScan(load)
		scan.scan(t, dir, load(dir))
		for route, where := range scan.routes {
			// Calls that are no registrations have the same names; a route has
			// a path.
			if _, at, _ := strings.Cut(route, " "); strings.Contains(at, "/") {
				t.Errorf("%s/%s registers %s: scan the package in scanMemberRoutes", dir, where, route)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The scan fails what it is there to find.
func TestTheMemberRouteScanFailsAGap(t *testing.T) {
	sources := map[string]map[string]string{
		"paths": {"paths.go": "package paths\nconst Base = \"/_cluster/\"\nconst Known = Base + \"known\"\n"},
	}
	const switched = `
func (f *memberForward) serveOwn(w http.ResponseWriter, r *http.Request) {
	switch path := r.URL.Path; {
	case strings.HasPrefix(path, askPrefix):
	case path == paths.Base+"own":
	%s
	default:
	}
}
const askPrefix = "/_member/ask/"
`
	known := map[string]string{"POST /_cluster/known": "why", "* /_member/ask/*": "why", "* /_cluster/own": "why"}
	file := func(tag, register, extraCase string) string {
		return tag + "package app\nimport (\n\t\"net/http\"\n\t\"strings\"\n\t\"gpuworks.ai/gpuworks/internal/server/paths\"\n)\n" +
			"func register(router chi.Router, path string) {\n\trouter.Post(paths.Known, nil)\n\t" + register + "\n}\n" +
			strings.Replace(switched, "%s", extraCase, 1)
	}
	for name, c := range map[string]struct {
		source string
		want   []string
	}{
		"complete":                 {file("", "router.Get(path, nil)", ""), nil},
		"a file behind a tag":      {file("//go:build linux && dqlite\n\n", `router.Post("/_cluster/new", nil)`, ""), []string{"registers POST /_cluster/new, which is on no list"}},
		"a mux":                    {file("", `mux.HandleFunc("/local", nil)`, ""), []string{"registers * /local, which is on no list"}},
		"a method":                 {file("", `router.Method(http.MethodPut, "/_cluster/new", nil)`, ""), []string{"registers PUT /_cluster/new, which is on no list"}},
		"a loop over methods":      {file("", `for _, m := range []string{http.MethodGet, http.MethodPost} { router.Method(m, "/_cluster/new", nil) }`, ""), []string{"registers POST /_cluster/new, which is on no list"}},
		"a loop over paths":        {file("", `for _, p := range []string{paths.Known, paths.Base + "new"} { router.Post(p, nil) }`, ""), []string{"registers POST /_cluster/new, which is on no list"}},
		"a path it cannot resolve": {file("", "router.Post(path, nil)", ""), []string{"registers a route whose path cannot be read"}},
		"a path from a call":       {file("", "router.Post(paths.Make(), nil)", ""), []string{"registers a route whose path cannot be read"}},
		"a prefix":                 {file("", `router.Route("/_cluster", nil)`, ""), []string{"registers routes under a prefix"}},
		"a mount":                  {file("", `router.Mount("/", other)`, ""), []string{"mounts a.go other, whose routes are not known here"}},
		"a case of the switch":     {file("", "", `case path == "/_member/new":`), []string{"registers * /_member/new, which is on no list"}},
		"a case it cannot read":    {file("", "", `case known[path]:`), []string{"is a case of serveOwn whose path cannot be read"}},
		"a case of another path":   {file("", "", `case path == f.own:`), []string{"is a case of serveOwn whose path cannot be read"}},
	} {
		t.Run(name, func(t *testing.T) {
			scan := newRouteScan(func(dir string) map[string]string { return sources[dir] })
			scan.scan(t, "app", map[string]string{"a.go": c.source})
			problems := memberRouteProblems(scan, nil, known, nil)
			if len(problems) != len(c.want) {
				t.Errorf("problems = %q, want %d", problems, len(c.want))
			}
			for _, want := range c.want {
				if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
					t.Errorf("problems = %q, want one with %q", problems, want)
				}
			}
		})
	}
	// The lists are held to the routes too.
	scan := newRouteScan(func(dir string) map[string]string { return sources[dir] })
	scan.scan(t, "app", map[string]string{"a.go": file("", "", "")})
	lists := maps.Clone(known)
	lists["* /_cluster/own"] = " "
	problems := memberRouteProblems(scan, []string{"POST /_cluster/known", "POST /_cluster/gone"}, lists, nil)
	for _, want := range []string{"* /_cluster/own has no reason", "POST /_cluster/known is listed more than once", "POST /_cluster/gone is listed, but nothing registers it"} {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
			t.Errorf("problems = %q, want one with %q", problems, want)
		}
	}
}
