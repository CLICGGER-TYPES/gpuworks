package memberdata

import (
	"path"
	"slices"
	"strings"
)

// Kind is what a control-plane cluster does with a path under a member's
// data directory.
type Kind uint8

const (
	// KindMaterial is bytes every member must be able to read: copied by
	// their digest to the other members under the rules of its material
	// class (ADR 0095, ADR 0115).
	KindMaterial Kind = iota + 1
	// KindMemberLocalFanOut is one copy per member, each holding what that
	// member received; a reader asks every member and merges the answers,
	// naming the members that did not answer.
	KindMemberLocalFanOut
	// KindMemberLocalByDesign belongs to this member only; its Reason says
	// why no other member needs it.
	KindMemberLocalByDesign
	// KindDerivable is a cache rebuilt from other data when it is missing.
	KindDerivable
	// KindDerivedTrustRoot is a trust root this member rebuilds from the
	// replicated database and never replicates: its writer is its guard, and
	// the Reason names that guard (ADR 0148 decision 3).
	KindDerivedTrustRoot
)

// String names the kind as the registry and its errors write it.
func (k Kind) String() string {
	switch k {
	case KindMaterial:
		return "material"
	case KindMemberLocalFanOut:
		return "member-local, fan-out read"
	case KindMemberLocalByDesign:
		return "member-local by design"
	case KindDerivable:
		return "derivable"
	case KindDerivedTrustRoot:
		return "member-local trust root derived from the replicated database"
	}
	return "unknown"
}

// Class is a material class: one source of durable application bytes that
// members replicate. Every consumer of material accounts for every class,
// including classes with no current references.
type Class string

const (
	ClassMasterSecret    Class = "master-secret"
	ClassMemberIdentity  Class = "member-identity"
	ClassCatalogPackage  Class = "catalog-package"
	ClassRuntimeAsset    Class = "runtime-asset"
	ClassOfflineImage    Class = "offline-image"
	ClassBenchmarkInput  Class = "benchmark-input"
	ClassBenchmarkDetail Class = "benchmark-detail"
	ClassModelLogo       Class = "model-logo"
	ClassSSHHostKeys     Class = "ssh-host-keys"
	ClassAgentOverride   Class = "agent-override"
	// ClassBatchFile is a batch input, output or error file (ADR 0120
	// decision 1), read at batch-files/<file id>.
	ClassBatchFile Class = "batch-file"
	// ClassCatalogOriginal is a template file exactly as a marketplace
	// publisher signed it, read at catalog-packages/received/<digest>.
	ClassCatalogOriginal Class = "catalog-original"
)

// Receive is what a member does with a class's files when another member's
// material manifest lists them, and what it checks once they are installed.
type Receive uint8

const (
	// ReceiveOwnIdentity is never installed or checked: each member keeps
	// its own keys, certificate and listener configuration.
	ReceiveOwnIdentity Receive = iota + 1
	// ReceiveCheckOnly is never installed, only checked against the
	// receiver's own copy (the master key, which every member already holds
	// before it receives anything).
	ReceiveCheckOnly
	// ReceivePackage is installed as a whole package tree, validated and
	// published at once under its digest.
	ReceivePackage
	// ReceiveInPackage arrives inside a ReceivePackage tree; its entries must
	// match that tree's.
	ReceiveInPackage
	// ReceiveFile is installed file by file at its consumer path.
	ReceiveFile
)

// Tier is how a difference in a class's files is judged (ADR 0148
// decision 1).
type Tier uint8

const (
	// TierTrustRoot decides whether a member is the member it claims to be,
	// what it decrypts with, which hosts it trusts and what runs as root on
	// the nodes. A negative finding about it closes the member.
	TierTrustRoot Tier = iota + 1
	// TierData is named by a replicated row that gives its digest. A
	// missing or differing file only degrades the requests that read it.
	TierData
)

// String names the tier as the registry and its errors write it.
func (t Tier) String() string {
	switch t {
	case TierTrustRoot:
		return "trust root"
	case TierData:
		return "data"
	}
	return "unknown"
}

// classDef is a material class with how a receiver treats it and its tier.
type classDef struct {
	class   Class
	receive Receive
	tier    Tier
}

// classes is every material class, the ones the material manifest names
// (ManifestClasses) first. A new class registers its paths below; most are
// ReceiveFile and need nothing else.
var classes = []classDef{
	{ClassMasterSecret, ReceiveCheckOnly, TierTrustRoot},
	{ClassMemberIdentity, ReceiveOwnIdentity, TierTrustRoot},
	{ClassCatalogPackage, ReceivePackage, TierData},
	{ClassRuntimeAsset, ReceiveInPackage, TierData},
	{ClassOfflineImage, ReceiveFile, TierData},
	{ClassBenchmarkInput, ReceiveFile, TierData},
	{ClassBenchmarkDetail, ReceiveFile, TierData},
	{ClassModelLogo, ReceiveFile, TierData},
	{ClassSSHHostKeys, ReceiveFile, TierTrustRoot},
	{ClassAgentOverride, ReceiveFile, TierTrustRoot},
	{ClassBatchFile, ReceiveFile, TierData},
	{ClassCatalogOriginal, ReceiveFile, TierData},
}

// manifestClassCount is how many of classes a material manifest names.
const manifestClassCount = 11

// ManifestClasses answers the classes a material manifest names, in order. A
// receiver compares the list with its own element by element, so it is part
// of the member protocol and changes only with the manifest version. A
// manifest lists the files of trust-root classes alone (ADR 0148 decision
// 2), so a new data class does not belong here: members before and after it
// keep accepting each other's manifests.
func ManifestClasses() []Class { return MaterialClasses()[:manifestClassCount] }

// MaterialClasses answers every material class.
func MaterialClasses() []Class {
	out := make([]Class, len(classes))
	for i, c := range classes {
		out[i] = c.class
	}
	return out
}

// ReceiveOf answers how a receiver treats class, and false for a name that
// is no material class.
func ReceiveOf(class Class) (Receive, bool) {
	for _, c := range classes {
		if c.class == class {
			return c.receive, true
		}
	}
	return 0, false
}

// TierOf answers the tier of class, and false for a name that is no
// material class.
func TierOf(class Class) (Tier, bool) {
	for _, c := range classes {
		if c.class == class {
			return c.tier, c.tier != 0
		}
	}
	return 0, false
}

// Secret answers whether class's bytes never leave the member that holds
// them: a receiver checks its own copy against the manifest's digest
// (ReceiveCheckOnly) or keeps its own (ReceiveOwnIdentity). Their bytes are
// never copied into material-replicas/, pushed or served; a manifest lists
// only their path, length and digest (ADR 0148 decision 1).
func Secret(class Class) bool {
	receive, ok := ReceiveOf(class)
	return ok && (receive == ReceiveCheckOnly || receive == ReceiveOwnIdentity)
}

// Backup is how a cluster backup carries a material path and a restore puts
// it back.
type Backup uint8

const (
	// BackupUnderData archives the path as data/<path> and a restore puts
	// it back at <path>.
	BackupUnderData Backup = iota + 1
	// BackupOwnName archives the path under its own name, outside data/
	// (the master key and the cluster enrollment directory).
	BackupOwnName
	// BackupRebuilt is not archived: a restore writes it anew for the
	// restored member (its join state and transport keys).
	BackupRebuilt
)

// Path is one registered path under the data directory.
type Path struct {
	// Name is the path relative to the data directory, with slashes. A name
	// ending in "/" is a directory and covers every file below it; any other
	// name is one file. An element other than the first may be a path.Match
	// pattern ("*" for any one name) or "**" for any number of names, none
	// included. Where several paths cover a file, the most specific one
	// classifies it (Lookup).
	Name string
	// Flat says a directory's files sit directly in it: a file in a
	// directory below is not covered.
	Flat bool
	Kind Kind
	// Class is the material class of a KindMaterial path; empty only for the
	// canonical copies of every class (material-replicas/).
	Class Class
	// Received is the consumer-path rule of a material path when it is wider
	// than Name: a receiver also takes a file this name covers as material
	// of the class. Empty means Name.
	Received string
	// Backup is how a cluster backup carries a KindMaterial path; zero for
	// every other kind, which a backup leaves out.
	Backup Backup
	// Reason is why the path is of its kind: the decision that says so, or
	// for KindMemberLocalByDesign why no other member needs it.
	Reason string
}

// Dir reports whether the path is a directory.
func (p Path) Dir() bool { return strings.HasSuffix(p.Name, "/") }

// TopLevel answers the first element of the path's name: the name directly
// under the data directory.
func (p Path) TopLevel() string {
	first, _, _ := strings.Cut(strings.TrimSuffix(p.Name, "/"), "/")
	return first
}

// registry is every path a server writes under its data directory. Business
// code that writes a new path registers it here first; the architecture
// check counts literal data directory names missing from it.
var registry = []Path{
	// Material (ADR 0095, ADR 0115, ADR 0120 decisions 1 and 2).
	{Name: "master.key", Kind: KindMaterial, Class: ClassMasterSecret, Backup: BackupOwnName,
		Reason: "the key every member decrypts the replicated secrets with (ADR 0095)"},
	{Name: "cluster-enrollment/", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupOwnName,
		Reason: "the cluster authority and this member's certificate (ADR 0095)"},
	{Name: "gpuworks.db.join/materials/", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "a joined member's identity materials (ADR 0095)"},
	{Name: "gpuworks.db.join/member.key", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "a joined member's key (ADR 0095)"},
	{Name: "gpuworks.db.join/config.json", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "a joined member's listener configuration (ADR 0095)"},
	{Name: "gpuworks.db.join/materials.commit", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "the commit marker of a joined member's identity materials (ADR 0095)"},
	{Name: "gpuworks.db.dqlite/.transport/", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "the database transport's keys (ADR 0095)"},
	{Name: "catalog-packages/", Kind: KindMaterial, Class: ClassCatalogPackage, Backup: BackupUnderData,
		Reason: "installed catalog packages, by digest (ADR 0095)"},
	{Name: "catalog-packages/**/assets/", Kind: KindMaterial, Class: ClassRuntimeAsset, Backup: BackupUnderData,
		Reason: "the runtime assets inside a catalog package, at <digest>/models/<model>/assets/ (ADR 0095)"},
	{Name: "catalog-packages/received/", Flat: true, Kind: KindMaterial, Class: ClassCatalogOriginal, Backup: BackupUnderData,
		Reason: "template files as their marketplace publisher signed them, by digest: a copy is verified again from these bytes whenever it is deployed, exported or copied"},
	{Name: "images/", Kind: KindMaterial, Class: ClassOfflineImage, Backup: BackupUnderData,
		Reason: "imported offline image archives (ADR 0095)"},
	{Name: "benchmark-artifacts/", Kind: KindMaterial, Class: ClassBenchmarkDetail, Backup: BackupUnderData,
		Reason: "per-request benchmark detail files (ADR 0095)"},
	{Name: "benchmark-artifacts/tokenizer-*", Kind: KindMaterial, Class: ClassBenchmarkInput, Backup: BackupUnderData,
		Received: "benchmark-artifacts/",
		Reason:   "uploaded and fetched benchmark tokenizers, named by content and referenced as artifact://<name> (ADR 0120 decision 2); a receiver takes an input anywhere in the directory, as it did before the registry, so a member that lists one elsewhere is not refused"},
	{Name: "model-logos/", Kind: KindMaterial, Class: ClassModelLogo, Backup: BackupUnderData,
		Reason: "uploaded model logos (ADR 0095)"},
	{Name: "ssh-hostkeys.json", Kind: KindMaterial, Class: ClassSSHHostKeys, Backup: BackupUnderData,
		Reason: "the SSH host keys installs and recovery trust on first use (ADR 0095)"},
	{Name: "dl/", Kind: KindMaterial, Class: ClassAgentOverride, Backup: BackupUnderData,
		Reason: "agent binaries an operator put in place of the embedded ones (ADR 0095)"},
	{Name: "batch-files/", Flat: true, Kind: KindMaterial, Class: ClassBatchFile, Backup: BackupUnderData,
		Reason: "batch input, output and error files, held on a majority before their row commits (ADR 0120 decision 1)"},
	{Name: "material-replicas/", Kind: KindMaterial, Backup: BackupUnderData,
		Reason: "this member's canonical copies of every class, by digest, which other members fetch from (ADR 0115)"},

	// One copy per member, read by fan-out (ADR 0120 decisions 3 and 4).
	{Name: "diagnostics/bundles/", Kind: KindMemberLocalFanOut,
		Reason: "a diagnostics bundle stays on the member that collected it; the list asks every member and a download is forwarded (ADR 0120 decision 3)"},
	{Name: "logs.db", Kind: KindMemberLocalFanOut,
		Reason: "log lines stay on the member that received them; searches ask every member (ADR 0120 decision 4)"},
	{Name: "metrics.db", Kind: KindMemberLocalFanOut,
		Reason: "metric samples stay on the member that received them; queries ask every member (ADR 0120 decision 4)"},
	{Name: "ux.db", Kind: KindMemberLocalFanOut,
		Reason: "request records stay on the member that received them; pages ask every member (ADR 0120 decision 4)"},
	{Name: "obs-replicas/", Kind: KindMemberLocalFanOut,
		Reason: "per-origin shadow replicas of peer members' metrics.db, logs.db and ux.db (restored from cluster backups or replicated from peers); obsfan reads them only when the origin is not answering as a live member (ADR 0155)"},

	// This member only.
	{Name: "gpuworks.db", Kind: KindMemberLocalByDesign,
		Reason: "a single server's database file; a cluster member's database is the engine's replica (ADR 0080)"},
	{Name: "gpuworks.db-wal", Kind: KindMemberLocalByDesign, Reason: "the single-server database's write-ahead log"},
	{Name: "gpuworks.db-shm", Kind: KindMemberLocalByDesign, Reason: "the single-server database's shared-memory index"},
	{Name: "gpuworks.db.dqlite/", Kind: KindMemberLocalByDesign,
		Reason: "this member's replica of the replicated database; the database engine replicates its content, not the material pass (ADR 0080)"},
	{Name: "gpuworks.db.join/", Kind: KindMemberLocalByDesign,
		Reason: "this member's staging and state while it joins a cluster"},
	{Name: "stats.db", Kind: KindMemberLocalByDesign,
		Reason: "every member samples the analytics series from the replicated database, so each copy is whole; the summaries move to the replicated database (ADR 0120 decision 4.3)"},
	{Name: "diagnostics/", Kind: KindMemberLocalByDesign,
		Reason: "this process's stall dumps and working files, collected into this member's bundles (ADR 0120 decision 3)"},
	{Name: "diagnostics/debug/", Kind: KindMemberLocalByDesign,
		Reason: "a debug session's capture belongs to the leadership term it ran in and ends with it; its files go into this member's bundles, which the list reads by fan-out"},
	{Name: "experience/", Kind: KindMemberLocalByDesign,
		Reason: "the experience environment runs beside a single server; a control-plane cluster refuses it with 409 EXPERIENCE_CLUSTER_MEMBER (GWKS-804, ADR 0120 decision 6.5)"},
	{Name: ".restore-in-progress", Kind: KindMemberLocalByDesign,
		Reason: "marks a restore of this data directory that has not finished"},
	{Name: ".scheduling-isolation-required", Kind: KindMemberLocalByDesign,
		Reason: "a restored member keeps scheduling closed until the old member is isolated"},
	{Name: "server.lock", Kind: KindMemberLocalByDesign,
		Reason: "the lock of the server process serving this data directory"},
	{Name: "admin-session.sock", Kind: KindMemberLocalByDesign,
		Reason: "local root Unix socket for issuing short-lived admin sessions while business is closed (ADR 0109 decision 19)"},
	{Name: "cluster-peer-origins.json", Kind: KindMemberLocalByDesign,
		Reason: "local cache of active cluster peers' HTTPS enrollment origins so a restarted member can refresh a stale transport policy before replicated SQL opens"},
	{Name: "baseline-exports/", Kind: KindMemberLocalByDesign,
		Reason: "per-admission temporary baseline export session files removed on expiry and server startup (ADR 0137 decision 19)"},
	{Name: "gpuworks.db.join.old/", Kind: KindMemberLocalByDesign,
		Reason: "temporary backup of previous join identity during crash-safe identity rotation (ADR 0137 decision 19)"},
	{Name: "gpuworks.db.join.staging/", Kind: KindMemberLocalByDesign,
		Reason: "staged replacement join identity during crash-safe identity rotation (ADR 0137 decision 19)"},
	{Name: ".gpuworks-pending-install.json", Kind: KindMemberLocalByDesign,
		Reason: "the installer's state for this host's installation"},
	{Name: "logs/", Kind: KindMemberLocalByDesign,
		Reason: "this process's own log file; diagnostics bundles already collect it per member (ADR 0120 decision 7.5)"},
	{Name: "cluster-backups/", Kind: KindMemberLocalByDesign,
		Reason: "a backup stays on the member that ran the command, and the operator copies it off the host (ADR 0120 decision 7.5)"},
	{Name: "expose/", Kind: KindMemberLocalByDesign,
		Reason: "the public entry point is configured per host, by that host's connector service (ADR 0120 decision 7.5)"},
	{Name: "marketplace/", Kind: KindMemberLocalByDesign,
		Reason: "operator-provisioned verification roots and input documents on this host. Accepted signed streams are stored in the catalog database"},
	{Name: "initial-credentials", Kind: KindMemberLocalByDesign,
		Reason: "the first administrator's password as the installation on this host printed it; it means nothing on another host (ADR 0120 decision 7.5)"},
	{Name: "material-quarantine/", Kind: KindMemberLocalByDesign,
		Reason: "mismatched data-tier consumer files moved aside before completion installs verified bytes from the canonical copy or a holder (ADR 0148 decision 8); bounded per member and never replicated"},
	{Name: "compshare-hostkeys.json", Kind: KindMemberLocalByDesign,
		Reason: "legacy CompShare SSH host-key file before GWKS-832: trusted pins now live in the replicated provider_ssh_host_keys table keyed by instance id; kept read-only for import and read-time promotion (ADR 0120 decision 9)"},
	{Name: "compshare-hostkeys.json.imported", Kind: KindMemberLocalByDesign,
		Reason: "legacy CompShare SSH host-key file renamed aside after all entries were imported into the replicated provider_ssh_host_keys table (ADR 0120 decision 9, ADR 0148 decision 1)"},

	// Trust roots this member rebuilds from the replicated database
	// (ADR 0148 decision 3).
	{Name: "gpuworks.db.dqlite/.transport/policy.json", Kind: KindDerivedTrustRoot,
		Reason: "the first member's transport policy: rebuilt every second from the replicated admissions (RefreshTransportAuthorization); publishing requires the revision to advance by one, the authority to stay, the source revision not to decrease, tombstones to be kept and removed keys to be revoked (identity.PublishTransportPolicy); a file that disagrees with the database in an unsafe direction fails the refresh and closes the member with transport_refresh_refused (GWKS-1092)"},
	{Name: "gpuworks.db.dqlite/.transport/.transport-policy-*", Kind: KindDerivedTrustRoot,
		Reason: "the transport policy writer's temporary file, renamed over policy.json under the same guard"},
	{Name: "gpuworks.db.join/transport-policy.json", Kind: KindDerivedTrustRoot,
		Reason: "a joined member's transport policy, applied from the replicated admissions under the same guard as the first member's (identity.ApplyTransportPolicySnapshot)"},

	// Rebuilt from other data.
	{Name: "offline/", Kind: KindDerivable,
		Reason: "offline installation packages the server assembles from its own executable and agents"},
	{Name: "agent-cache/", Kind: KindDerivable,
		Reason: "agent binaries unpacked from the executable's embedded pack, by manifest digest"},
	{Name: "agent-upgrades/", Kind: KindDerivable,
		Reason: "sealed upgrade artifacts, sealed again from the manifest by a new leader (ADR 0090 decision 10)"},

	// The plugin directory.
	{Name: "plugins/", Kind: KindMemberLocalByDesign,
		Reason: "plugins are refused on a cluster (ADR 0120 decision 5 interim); full design GWKS-1019"},
}

// Registry answers every registered path.
func Registry() []Path { return slices.Clone(registry) }

// Lookup answers the registered path that covers name, a slash path relative
// to the data directory: the most specific one (the most literal elements,
// then the most elements), and false when no path covers it.
func Lookup(name string) (Path, bool) {
	parts, ok := splitName(name)
	if !ok {
		return Path{}, false
	}
	var best Path
	bestLiterals, bestLength := -1, -1
	for _, p := range registry {
		if !p.covers(p.Name, parts) {
			continue
		}
		elements := strings.Split(strings.TrimSuffix(p.Name, "/"), "/")
		literals := 0
		for _, element := range elements {
			if !strings.ContainsAny(element, "*?[") {
				literals++
			}
		}
		if literals > bestLiterals || (literals == bestLiterals && len(elements) > bestLength) {
			best, bestLiterals, bestLength = p, literals, len(elements)
		}
	}
	return best, bestLiterals >= 0
}

// ConsumerPath reports whether name, a slash path relative to the data
// directory, is where a consumer of class reads its material: a path of the
// class (or its wider Received rule) covers it. This is the check a
// receiver makes of every entry of another member's manifest.
func ConsumerPath(class Class, name string) bool {
	parts, ok := splitName(name)
	if !ok {
		return false
	}
	for _, p := range registry {
		if p.Kind != KindMaterial || p.Class != class || class == "" {
			continue
		}
		rule := p.Name
		if p.Received != "" {
			rule = p.Received
		}
		if p.covers(rule, parts) {
			return true
		}
	}
	return false
}

// ClassDir answers the one directory a class's files are read from, relative
// to the data directory, and false when the class has no single directory.
func ClassDir(class Class) (string, bool) {
	var dir string
	for _, p := range ClassPaths(class) {
		if !p.Dir() || strings.ContainsAny(p.Name, "*?[") {
			return "", false
		}
		if dir != "" {
			return "", false
		}
		dir = strings.TrimSuffix(p.Name, "/")
	}
	return dir, dir != ""
}

// splitName answers the elements of a clean relative slash path.
func splitName(name string) ([]string, bool) {
	if name == "" || strings.HasSuffix(name, "/") || path.IsAbs(name) || path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00") {
		return nil, false
	}
	return strings.Split(name, "/"), true
}

// covers reports whether rule, a name of p's shape, covers the file parts:
// a file rule matches it whole; a directory rule matches a prefix of it and
// leaves at least one element below (exactly one when p is Flat).
func (p Path) covers(rule string, parts []string) bool {
	dir := strings.HasSuffix(rule, "/")
	elements := strings.Split(strings.TrimSuffix(rule, "/"), "/")
	if !dir {
		return matchElements(elements, parts)
	}
	for n := len(parts) - 1; n >= 1; n-- {
		if p.Flat && n != len(parts)-1 {
			continue
		}
		if matchElements(elements, parts[:n]) {
			return true
		}
	}
	return false
}

// matchElements matches pattern elements against parts whole; "**" matches
// any number of parts, none included.
func matchElements(elements, parts []string) bool {
	if len(elements) == 0 {
		return len(parts) == 0
	}
	if elements[0] == "**" {
		for i := 0; i <= len(parts); i++ {
			if matchElements(elements[1:], parts[i:]) {
				return true
			}
		}
		return false
	}
	if len(parts) == 0 {
		return false
	}
	if ok, err := path.Match(elements[0], parts[0]); err != nil || !ok {
		return false
	}
	return matchElements(elements[1:], parts[1:])
}

// Declared reports whether a name directly under the data directory is a
// registered path or the first element of one.
func Declared(topLevel string) bool {
	return slices.ContainsFunc(registry, func(p Path) bool { return p.TopLevel() == topLevel })
}

// ClassPaths answers the registered paths of a material class.
func ClassPaths(class Class) []Path {
	var paths []Path
	for _, p := range registry {
		if p.Kind == KindMaterial && p.Class == class {
			paths = append(paths, p)
		}
	}
	return paths
}

// BackupUnderDataNames answers the names directly under the data directory
// that a cluster backup archives as data/<name> and a restore puts back:
// the directories and the files, each sorted.
func BackupUnderDataNames() (directories, files []string) {
	return backupNames(BackupUnderData)
}

// BackupOwnNames answers the names directly under the data directory that a
// cluster backup archives under their own names and a restore puts back:
// the directories and the files, each sorted.
func BackupOwnNames() (directories, files []string) {
	return backupNames(BackupOwnName)
}

func backupNames(rule Backup) (directories, files []string) {
	for _, p := range registry {
		if p.Kind != KindMaterial || p.Backup != rule {
			continue
		}
		top := p.TopLevel()
		if p.Dir() || strings.Contains(strings.TrimSuffix(p.Name, "/"), "/") {
			if !slices.Contains(directories, top) {
				directories = append(directories, top)
			}
			continue
		}
		if !slices.Contains(files, top) {
			files = append(files, top)
		}
	}
	slices.Sort(directories)
	slices.Sort(files)
	return directories, files
}
