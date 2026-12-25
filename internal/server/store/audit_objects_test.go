package store

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// Each constructor names its object by a stable id, and the event goes to the
// tenant the object belongs to, whoever the caller is.
func TestAuditObjectsAreFiledWhereTheyBelong(t *testing.T) {
	const caller = TenantID(7)
	model := &Model{ID: 3, Name: "qwen"}
	for _, c := range []struct {
		obj            AuditObject
		kind, id, name string
		tenant         TenantID
	}{
		{AuditObject{}, "", "", "", caller},
		{UserAuditObject(&User{ID: 4, Username: "ann", TenantID: 2}), "user", "4", "ann", 2},
		{PlatformTokenAuditObject(&PlatformToken{ID: 5, Name: "ci", TenantID: 2}), "platform_token", "5", "ci", 2},
		{APIKeyAuditObject(&APIKey{ID: 6, Prefix: "gw-abc", Name: "app", TenantID: 2}), "api_key", "gw-abc", "app", 2},
		{DeploymentAuditObject(&Deployment{ID: 8, Name: "chat", TenantID: 2}), "deployment", "8", "chat", 2},
		{NodeAuditObject(&Node{UUID: "n-1", Name: "rack-1", Hostname: "host-a"}), "node", "n-1", "rack-1", DefaultTenantID},
		{NodeAuditObject(&Node{UUID: "n-1", Hostname: "host-a"}), "node", "n-1", "host-a", DefaultTenantID},
		{ModelAuditObject(model), "model", "3", "qwen", DefaultTenantID},
		{RegisteredModelAuditObject(model), "model", "3", "qwen", caller},
		{SettingAuditObject("auth_policy"), "setting", "auth_policy", "auth_policy", DefaultTenantID},
		{PriorityClassAuditObject("gold"), "priority_class", "gold", "gold", DefaultTenantID},
		{TenantAuditObject(&Tenant{ID: 2, Slug: "acme"}), "tenant", "2", "acme", DefaultTenantID},
	} {
		tenant, err := c.obj.filedIn(caller)
		if err != nil || tenant != c.tenant || c.obj.kind != c.kind || c.obj.id != c.id || c.obj.name != c.name {
			t.Errorf("%+v is filed in %d (%v), want %s %s %q in %d", c.obj, tenant, err, c.kind, c.id, c.name, c.tenant)
		}
	}
}

// An event that would go to no tenant, or to the wrong one, fails the write.
func TestAnAuditMistakeFailsTheWrite(t *testing.T) {
	nobody, robot := testAudit(), SystemAudit("robot", "tests.write")
	nobody.Tenant = 0
	for name, c := range map[string]struct {
		a   Audit
		obj AuditObject
	}{
		"a tenant object without a tenant":     {testAudit(), UserAuditObject(&User{ID: 4})},
		"a platform object with a tenant":      {testAudit(), AuditObject{kind: auditObjectNode, id: "n-1", tenant: 2}},
		"an unknown kind":                      {testAudit(), AuditObject{kind: "gadget", id: "1"}},
		"an object without a kind":             {testAudit(), AuditObject{id: "1"}},
		"a row that has no id yet":             {testAudit(), ModelAuditObject(&Model{Name: "qwen"})},
		"no object and no tenant":              {nobody, AuditObject{}},
		"a registered model without a tenant":  {nobody, RegisteredModelAuditObject(&Model{ID: 3})},
		"a system source outside the set":      {robot, PriorityClassAuditObject("high")},
		"nobody":                               {Audit{}, PriorityClassAuditObject("high")},
		"an action only the storage may write": {SystemAudit(AuditSourceRetention, auditlog.ActionTrim), PriorityClassAuditObject("high")},
	} {
		for _, k := range everyAuditStore(t) {
			err := k.s.auditedTx(t.Context(), c.a, txOn(k.s.db), func(tx *gorm.DB, rec *auditTx) error {
				return errors.Join(setClassText(tx, "changed"), rec.ok(c.obj))
			})
			if !errors.Is(err, auditlog.ErrInvalidEvent) || classNames(t, k.s)["high"] != "" || len(k.events()) != 0 {
				t.Errorf("%s, %s: %v, text %q, events %+v", name, k.name, err, classNames(t, k.s)["high"], k.events())
			}
		}
	}
}

// Every source SystemAudit names is one the store accepts, without a user.
func TestSystemAuditSources(t *testing.T) {
	s := newAuditStore(t)
	for i, source := range auditSources {
		if err := s.AppendAudit(t.Context(), SystemAudit(source, "tests.run"), SettingAuditObject("k"), AuditResultOK, ""); err != nil {
			t.Fatalf("%s: %v", source, err)
		}
		if e := wantOneChain(t, s, i+1)[i].event(); e.ActorKind != auditlog.ActorSystem || e.ActorName != source || e.ActorUserID != 0 || e.TenantID != 1 {
			t.Errorf("%s left %+v", source, e)
		}
	}
}

// auditObjectEntities are the entities behind the object kinds. An audit event
// is the one whose kind differs from its entity: what is done to the record is
// the platform's.
var auditObjectEntities = map[string]string{
	auditObjectUser: "User", auditObjectPlatformToken: "PlatformToken", auditObjectAPIKey: "APIKey", auditObjectDeployment: "Deployment",
	auditObjectNode: "Node", auditObjectModel: "Model", auditObjectSetting: "Setting", auditObjectPriorityClass: "PriorityClass",
	auditObjectTenant: "Tenant",
}

// A kind belongs to whom its entity says it does.
func TestAuditObjectOwnersMatchTheEntities(t *testing.T) {
	owners := entityOwners(t)
	for kind, owner := range auditObjectOwners {
		if kind == auditObjectEvent {
			continue
		}
		want := map[string]auditOwner{"tenant.": auditOwnerTenant, "platform.": auditOwnerPlatform}[owners[auditObjectEntities[kind]]]
		if want == 0 || owner != want {
			t.Errorf("%s has owner %d; its entity %q is %q", kind, owner, auditObjectEntities[kind], owners[auditObjectEntities[kind]])
		}
	}
}

// entityOwners is what the Ownership comment of each type says.
func entityOwners(t *testing.T) map[string]string {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{}
	for _, path := range paths {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			decl, ok := d.(*ast.GenDecl)
			if !ok || decl.Tok != token.TYPE || decl.Doc == nil {
				continue
			}
			if _, owner, found := strings.Cut(decl.Doc.Text(), "Ownership: "); found {
				owners[decl.Specs[0].(*ast.TypeSpec).Name.Name] = strings.TrimSpace(strings.SplitN(owner, "\n", 2)[0])
			}
		}
	}
	return owners
}

// auditMade matches the ways another package can make a store.Audit without
// saying who acts.
var auditMade = regexp.MustCompile(`\bstore\.Audit\{|\bnew\(store\.Audit\)|\bvar\s+\w+\s+store\.Audit\b`)

// Outside this package only the API's audit value of a request makes a
// store.Audit: an empty one compiles, so a caller that has none to pass, a test
// included, takes SystemAudit instead of making one up.
func TestOnlyTheRequestValueMakesAnAudit(t *testing.T) {
	for _, text := range []string{"x(store.Audit{})", "new(store.Audit)", "var a store.Audit"} {
		if !auditMade.MatchString(text) {
			t.Errorf("the scan does not see %q", text)
		}
	}
	const request = "internal/server/api/audit.go"
	seen := false
	root := filepath.Join("..", "..", "..")
	for _, dir := range []string{"cmd", "internal", "test"} {
		if err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			source, err := os.ReadFile(path)
			if err != nil || !auditMade.Match(source) {
				return err
			}
			name, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			name = filepath.ToSlash(name)
			if name == "internal/server/store/audit_objects_test.go" {
				return nil // the samples above
			}
			if name != request {
				t.Errorf("%s makes a store.Audit; pass on the request's, or store.SystemAudit", name)
			}
			seen = seen || name == request
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !seen {
		t.Errorf("%s makes no store.Audit any more", request)
	}
}
