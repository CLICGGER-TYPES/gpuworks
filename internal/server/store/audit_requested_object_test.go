package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Only an id of the kind's form is taken, and its event is the caller's
// whoever the object belongs to.
func TestRequestedAuditObjects(t *testing.T) {
	uuid := strings.Repeat("0a", 16)
	for kind, ids := range map[string]struct{ good, bad []string }{
		auditObjectUser:          {[]string{"1", "42"}, []string{"0", "007", "+7", "-1", "x", "7 ", "99999999999999999999"}},
		auditObjectPlatformToken: {[]string{"5"}, []string{"gwp_0123456789"}},
		auditObjectDeployment:    {[]string{"8"}, []string{"chat"}},
		auditObjectModel:         {[]string{"3"}, []string{"qwen"}},
		auditObjectTenant:        {[]string{"2"}, []string{"acme"}},
		auditObjectNode:          {[]string{uuid}, []string{"n-1", strings.ToUpper(uuid), uuid + "0"}},
		auditObjectAPIKey:        {[]string{"gw-012345678"}, []string{"gw-0123456789", "gw-01", "sk-012345678"}},
		auditObjectSetting:       {[]string{"network", "auth_policy", "branding"}, []string{"scheduling.owner", "my_password"}},
		auditObjectPriorityClass: {[]string{"gold"}, []string{"Not a name"}},
		auditObjectEvent:         {nil, []string{"1"}},
		"gadget":                 {nil, []string{"1"}},
	} {
		for _, id := range ids.good {
			obj, ok := RequestedAuditObject(kind, id)
			tenant, err := obj.filedIn(7)
			if !ok || err != nil || tenant != 7 || obj.kind != kind || obj.id != id || obj.name != "" {
				t.Errorf("%s %q = %+v, %v, filed in %d (%v)", kind, id, obj, ok, tenant, err)
			}
		}
		for _, id := range append(ids.bad, "") {
			if obj, ok := RequestedAuditObject(kind, id); ok || obj != (AuditObject{}) {
				t.Errorf("%s %q was taken as %+v", kind, id, obj)
			}
		}
	}
}

// Every declared setting key can be the object of a refusal, but the start of
// the nodes' own keys.
func TestEveryDeclaredSettingKeyIsKnown(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if kind, ok := spec.Type.(*ast.Ident); !ok || kind.Name != "SettingKey" || len(spec.Values) != 1 {
				return true
			}
			key, err := strconv.Unquote(spec.Values[0].(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			found++
			if want := key != string(SettingNetworkNodePrefix); knownSettingKey(SettingKey(key)) != want {
				t.Errorf("%s: %q is known %v, want %v: add it to otherSettingKeys", spec.Names[0], key, !want, want)
			}
			return true
		})
	}
	if found < 20 {
		t.Errorf("found only %d declared keys", found)
	}
}
