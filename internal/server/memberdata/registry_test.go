package memberdata

import (
	"path"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/benchrun"
)

// Every registered path is one of the five kinds, says why, and carries
// exactly the fields its kind has: a material path its class (only the
// canonical copies of every class have none) and how a backup carries it,
// any other kind neither. Names are clean relative slash paths, each once.
func TestEveryRegisteredPathIsOneKindAndSaysWhy(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range Registry() {
		name := strings.TrimSuffix(p.Name, "/")
		if name == "" || path.IsAbs(name) || path.Clean(name) != name || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00") {
			t.Errorf("%q is not a clean path relative to the data directory", p.Name)
		}
		for _, element := range strings.Split(name, "/") {
			if _, err := path.Match(element, "x"); err != nil {
				t.Errorf("%q: element %q is not a pattern: %v", p.Name, element, err)
			}
		}
		if strings.ContainsAny(p.TopLevel(), "*?[") {
			t.Errorf("%q: the name directly under the data directory must be literal", p.Name)
		}
		if p.Flat && !p.Dir() {
			t.Errorf("%q is flat but no directory", p.Name)
		}
		if seen[p.Name] {
			t.Errorf("%q is registered twice", p.Name)
		}
		seen[p.Name] = true
		if strings.TrimSpace(p.Reason) == "" {
			t.Errorf("%q gives no reason for its kind", p.Name)
		}
		switch p.Kind {
		case KindMaterial:
			if p.Class == "" && p.Name != "material-replicas/" {
				t.Errorf("material path %q has no class", p.Name)
			}
			if p.Class != "" && !slices.Contains(MaterialClasses(), p.Class) {
				t.Errorf("material path %q has class %q, which is not a material class", p.Name, p.Class)
			}
			if p.Received != "" && !ConsumerPath(p.Class, strings.TrimSuffix(p.Received, "/")+"/x") {
				t.Errorf("material path %q: its wider receive rule %q is not a consumer path of its class", p.Name, p.Received)
			}
			if p.Backup == 0 {
				t.Errorf("material path %q does not say how a cluster backup carries it", p.Name)
			}
		case KindMemberLocalFanOut, KindMemberLocalByDesign, KindDerivable, KindDerivedTrustRoot:
			if p.Class != "" || p.Backup != 0 || p.Received != "" {
				t.Errorf("%s path %q has a material class or backup rule", p.Kind, p.Name)
			}
		default:
			t.Errorf("%q has no kind", p.Name)
		}
	}
}

// Every material class has the paths its bytes are read from, so a class
// cannot be added without saying where it lives, and the class list keeps
// the manifest order members compare element by element.
func TestEveryMaterialClassHasItsPaths(t *testing.T) {
	want := []Class{
		ClassMasterSecret, ClassMemberIdentity, ClassCatalogPackage, ClassRuntimeAsset,
		ClassOfflineImage, ClassBenchmarkInput, ClassBenchmarkDetail,
		ClassModelLogo, ClassSSHHostKeys, ClassAgentOverride, ClassBatchFile,
		ClassCatalogOriginal,
	}
	if got := MaterialClasses(); !slices.Equal(got, want) {
		t.Fatalf("material classes = %v, want %v in this order: a new class is appended", got, want)
	}
	// A receiver compares the list in a manifest element by element. Members
	// of different builds refuse each other when it changes.
	if got := ManifestClasses(); !slices.Equal(got, want[:11]) {
		t.Fatalf("manifest classes = %v, want %v whatever data classes are added", got, want[:11])
	}
	for _, class := range MaterialClasses() {
		if len(ClassPaths(class)) == 0 {
			t.Errorf("material class %q has no registered path", class)
		}
	}
}

// Lookup answers the most specific registered path, a literal element
// winning over a pattern, and nothing for a name no path covers.
func TestLookupAnswersTheMostSpecificPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
		kind Kind
		ok   bool
	}{
		{"master.key", "master.key", KindMaterial, true},
		{"catalog-packages/" + strings.Repeat("a", 64) + "/package.yaml", "catalog-packages/", KindMaterial, true},
		{"catalog-packages/" + strings.Repeat("a", 64) + "/models/qwen/assets/runtime.bin", "catalog-packages/**/assets/", KindMaterial, true},
		{"catalog-packages/" + strings.Repeat("a", 64) + "/assets/runtime.bin", "catalog-packages/**/assets/", KindMaterial, true},
		{"benchmark-artifacts/tokenizer-0123456789abcdef.json", "benchmark-artifacts/tokenizer-*", KindMaterial, true},
		{"benchmark-artifacts/run-1-point-1.jsonl.gz", "benchmark-artifacts/", KindMaterial, true},
		{"gpuworks.db.join/materials/bundle.json", "gpuworks.db.join/materials/", KindMaterial, true},
		{"gpuworks.db.join/state", "gpuworks.db.join/", KindMemberLocalByDesign, true},
		{"gpuworks.db.dqlite/.transport/policy.json", "gpuworks.db.dqlite/.transport/policy.json", KindDerivedTrustRoot, true},
		{"gpuworks.db.dqlite/.transport/.transport-policy-123", "gpuworks.db.dqlite/.transport/.transport-policy-*", KindDerivedTrustRoot, true},
		{"gpuworks.db.dqlite/.transport/node.key", "gpuworks.db.dqlite/.transport/", KindMaterial, true},
		{"gpuworks.db.join/transport-policy.json", "gpuworks.db.join/transport-policy.json", KindDerivedTrustRoot, true},
		{"gpuworks.db.dqlite/cluster.yaml", "gpuworks.db.dqlite/", KindMemberLocalByDesign, true},
		{"cluster-peer-origins.json", "cluster-peer-origins.json", KindMemberLocalByDesign, true},
		{"diagnostics/bundles/b-1.tar.gz", "diagnostics/bundles/", KindMemberLocalFanOut, true},
		{"obs-replicas/2/metrics.db", "obs-replicas/", KindMemberLocalFanOut, true},
		{"diagnostics/stalls/1.txt", "diagnostics/", KindMemberLocalByDesign, true},
		{"material-quarantine/offline-image/20261218T000000Z-x.tar", "material-quarantine/", KindMemberLocalByDesign, true},
		{"plugins/acme/data/state.db", "plugins/", KindMemberLocalByDesign, true},
		{"plugins/.index/acme/index.json", "plugins/", KindMemberLocalByDesign, true},
		{"batch-files/file-1", "batch-files/", KindMaterial, true},
		{"batch-files/sub/file-1", "", 0, false},
		{"agent-cache/abc/agent", "agent-cache/", KindDerivable, true},
		{"master.key/x", "", 0, false},
		{"unregistered.json", "", 0, false},
		{"../master.key", "", 0, false},
		{"/master.key", "", 0, false},
		{"master.key/", "", 0, false},
		{"catalog-packages", "", 0, false},
	} {
		got, ok := Lookup(tc.name)
		if ok != tc.ok || got.Name != tc.want || got.Kind != tc.kind {
			t.Errorf("Lookup(%q) = %q %s %v, want %q %s %v", tc.name, got.Name, got.Kind, ok, tc.want, tc.kind, tc.ok)
		}
	}
}

// What a cluster backup archives is read off the registry: every material
// path but the rebuilt identity, under data/ or under its own name.
func TestBackupNamesComeFromTheRegistry(t *testing.T) {
	directories, files := BackupUnderDataNames()
	if want := []string{"batch-files", "benchmark-artifacts", "catalog-packages", "dl", "images", "material-replicas", "model-logos"}; !slices.Equal(directories, want) {
		t.Errorf("directories archived under data/ = %v, want %v", directories, want)
	}
	if want := []string{"ssh-hostkeys.json"}; !slices.Equal(files, want) {
		t.Errorf("files archived under data/ = %v, want %v", files, want)
	}
	directories, files = BackupOwnNames()
	if want := []string{"cluster-enrollment"}; !slices.Equal(directories, want) {
		t.Errorf("directories archived under their own names = %v, want %v", directories, want)
	}
	if want := []string{"master.key"}; !slices.Equal(files, want) {
		t.Errorf("files archived under their own names = %v, want %v", files, want)
	}
	underDirs, underFiles := BackupUnderDataNames()
	ownDirs, ownFiles := BackupOwnNames()
	for _, p := range Registry() {
		archived := slices.Concat(underDirs, underFiles, ownDirs, ownFiles)
		switch {
		case p.Kind == KindMaterial && p.Backup != BackupRebuilt && !slices.Contains(archived, p.TopLevel()):
			t.Errorf("material path %q is not archived", p.Name)
		case p.Kind != KindMaterial && slices.Contains(archived, p.Name):
			t.Errorf("%s path %q is archived", p.Kind, p.Name)
		}
	}
}

// Declared answers the names directly under the data directory the registry
// covers.
func TestDeclaredTopLevelNames(t *testing.T) {
	for _, name := range []string{"master.key", "plugins", "gpuworks.db.join", "logs.db", "agent-cache", "material-quarantine", "obs-replicas"} {
		if !Declared(name) {
			t.Errorf("Declared(%q) = false", name)
		}
	}
	for _, name := range []string{"", "plugins/acme", "unregistered", "*"} {
		if Declared(name) {
			t.Errorf("Declared(%q) = true", name)
		}
	}
}

// The benchmark tokenizer references are of the material reference form.
func TestTokenizerReferencesUseTheMaterialScheme(t *testing.T) {
	if benchrun.ArtifactTokenizerScheme != RefScheme {
		t.Fatalf("benchrun.ArtifactTokenizerScheme = %q, memberdata.RefScheme = %q", benchrun.ArtifactTokenizerScheme, RefScheme)
	}
}

// A receiver takes a manifest entry only at a path its class's consumer
// reads, the rule each class had before the registry: the narrowest is a
// batch file directly in its directory, the widest an asset anywhere under a
// package.
func TestConsumerPathIsEachClassRule(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, tc := range []struct {
		class Class
		name  string
		want  bool
	}{
		{ClassMasterSecret, "master.key", true},
		{ClassMasterSecret, "benchmark-artifacts/master.key", false},
		{ClassMemberIdentity, "cluster-enrollment/ca.key", true},
		{ClassMemberIdentity, "cluster-enrollment/sub/x", true},
		{ClassMemberIdentity, "gpuworks.db.join/materials/bundle.json", true},
		{ClassMemberIdentity, "gpuworks.db.join/member.key", true},
		{ClassMemberIdentity, "gpuworks.db.join/state", false},
		{ClassMemberIdentity, "gpuworks.db.dqlite/.transport/policy.json", true},
		{ClassMemberIdentity, "gpuworks.db.dqlite/cluster.yaml", false},
		{ClassMemberIdentity, "dl/ca.key", false},
		{ClassCatalogPackage, "catalog-packages/" + digest + "/package.yaml", true},
		{ClassCatalogPackage, "catalog-packages/" + digest + "/models/m/assets/x", true},
		{ClassRuntimeAsset, "catalog-packages/" + digest + "/models/m/assets/x", true},
		{ClassRuntimeAsset, "catalog-packages/assets/x", true},
		{ClassRuntimeAsset, "catalog-packages/" + digest + "/package.yaml", false},
		{ClassRuntimeAsset, "catalog-packages/" + digest + "/assets", false},
		{ClassOfflineImage, "images/a/b.tar", true},
		{ClassBenchmarkInput, "benchmark-artifacts/tokenizer-0123.json", true},
		{ClassBenchmarkInput, "benchmark-artifacts/legacy.json", true},
		{ClassBenchmarkDetail, "benchmark-artifacts/run-1.jsonl.gz", true},
		{ClassBenchmarkDetail, "benchmark-artifacts/tokenizer-0123.json", true},
		{ClassModelLogo, "model-logos/logo.png", true},
		{ClassSSHHostKeys, "ssh-hostkeys.json", true},
		{ClassSSHHostKeys, "compshare-hostkeys.json", false},
		{ClassSSHHostKeys, "ssh-hostkeys.json.tmp", false},
		{ClassAgentOverride, "dl/gpuworks-agent-linux-amd64", true},
		{ClassBatchFile, "batch-files/file-1", true},
		{ClassBatchFile, "batch-files/sub/file-1", false},
		{ClassBatchFile, "batch-files", false},
		{ClassCatalogOriginal, "catalog-packages/received/" + digest, true},
		{ClassCatalogOriginal, "catalog-packages/received/a/" + digest, false},
		{ClassCatalogOriginal, "catalog-packages/" + digest + "/package.yaml", false},
		{"", "material-replicas/aa/" + digest, false},
		{Class("plugin-package"), "plugins/acme", false},
		{ClassModelLogo, "../model-logos/x", false},
		{ClassModelLogo, "model-logos/../master.key", false},
		{ClassModelLogo, "/model-logos/x", false},
		{ClassModelLogo, "model-logos/x/", false},
	} {
		if got := ConsumerPath(tc.class, tc.name); got != tc.want {
			t.Errorf("ConsumerPath(%s, %q) = %v, want %v", tc.class, tc.name, got, tc.want)
		}
	}
}

// Every class says how a receiver treats it, and the classes read from one
// directory answer it.
func TestEveryClassSaysHowAReceiverTreatsIt(t *testing.T) {
	for _, class := range MaterialClasses() {
		if receive, ok := ReceiveOf(class); !ok || receive == 0 {
			t.Errorf("class %q has no receive rule", class)
		}
	}
	if _, ok := ReceiveOf("plugin-package"); ok {
		t.Error("a name that is no class has a receive rule")
	}
	for class, want := range map[Class]string{
		ClassCatalogPackage: "catalog-packages", ClassOfflineImage: "images", ClassBenchmarkDetail: "benchmark-artifacts",
		ClassModelLogo: "model-logos", ClassAgentOverride: "dl", ClassBatchFile: "batch-files",
		ClassCatalogOriginal: "catalog-packages/received",
	} {
		if got, ok := ClassDir(class); !ok || got != want {
			t.Errorf("ClassDir(%s) = %q, %v; want %q", class, got, ok, want)
		}
	}
	for _, class := range []Class{ClassMasterSecret, ClassMemberIdentity, ClassSSHHostKeys, ClassBenchmarkInput, ClassRuntimeAsset} {
		if got, ok := ClassDir(class); ok {
			t.Errorf("ClassDir(%s) = %q, want none", class, got)
		}
	}
}

// Every class declares its tier, there are only two, and the tiers are the
// ones ADR 0148 decision 1 lists: a class added without one fails here, and
// so does a class moved between them without changing this table.
func TestEveryClassDeclaresItsTier(t *testing.T) {
	want := map[Class]Tier{
		ClassMasterSecret: TierTrustRoot, ClassMemberIdentity: TierTrustRoot,
		ClassSSHHostKeys: TierTrustRoot, ClassAgentOverride: TierTrustRoot,
		ClassCatalogPackage: TierData, ClassRuntimeAsset: TierData, ClassOfflineImage: TierData,
		ClassBenchmarkInput: TierData, ClassBenchmarkDetail: TierData, ClassModelLogo: TierData,
		ClassBatchFile: TierData, ClassCatalogOriginal: TierData,
	}
	for _, class := range MaterialClasses() {
		tier, ok := TierOf(class)
		if !ok || (tier != TierTrustRoot && tier != TierData) {
			t.Errorf("class %q declares no tier (%v, %v)", class, tier, ok)
			continue
		}
		if tier != want[class] {
			t.Errorf("class %q is %s, want %s", class, tier, want[class])
		}
	}
	if len(want) != len(MaterialClasses()) {
		t.Errorf("the tier table lists %d classes, the registry %d", len(want), len(MaterialClasses()))
	}
	if _, ok := TierOf("plugin-package"); ok {
		t.Error("a name that is no class has a tier")
	}
}

// GWKS-1107. Exactly the master key and the member identity are secret: no
// other class is kept out of the canonical copies, and a name that is no
// class is not secret (ADR 0148 decision 1).
func TestOnlyTheMasterKeyAndMemberIdentityAreSecret(t *testing.T) {
	for _, class := range MaterialClasses() {
		want := class == ClassMasterSecret || class == ClassMemberIdentity
		if got := Secret(class); got != want {
			t.Errorf("Secret(%q) = %v, want %v", class, got, want)
		}
	}
	if Secret("plugin-package") {
		t.Error("a name that is no class is secret")
	}
}

// A derived trust root is never material: no class path covers it as a
// consumer path that the scan would read, and Lookup classifies the policy
// files by their own rows, not by the transport directory around them.
func TestDerivedTrustRootsAreNotMaterial(t *testing.T) {
	for _, name := range []string{
		"gpuworks.db.dqlite/.transport/policy.json",
		"gpuworks.db.dqlite/.transport/.transport-policy-0",
		"gpuworks.db.join/transport-policy.json",
	} {
		p, ok := Lookup(name)
		if !ok || p.Kind != KindDerivedTrustRoot {
			t.Errorf("Lookup(%q) = %q %s, want a derived trust root", name, p.Name, p.Kind)
		}
	}
}
