package deployment

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/storagerules"
)

// storageRefused is what a refused definition, probe or create says: its
// Kind, its product code ("" for none), its text and its params.
type storageRefused struct {
	kind   Kind
	code   string
	text   string
	params map[string]any
}

func (want storageRefused) check(t *testing.T, err error) {
	t.Helper()
	if err == nil || KindOf(err) != want.kind || err.Error() != want.text {
		t.Fatalf("err = %v (kind %d), want %q (kind %d)", err, KindOf(err), want.text, want.kind)
	}
	var product *messages.ProductError
	if !errors.As(err, &product) {
		if want.code != "" {
			t.Fatalf("err = %v without a code, want %s", err, want.code)
		}
		return
	}
	if product.Code() != want.code || !reflect.DeepEqual(product.Params(), want.params) {
		t.Fatalf("refused with %q %v, want %q %v", product.Code(), product.Params(), want.code, want.params)
	}
}

func storageRefusalCode(t *testing.T, err error) string {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) || KindOf(err) != KindInvalid {
		t.Fatalf("error = %v (kind %d), want an invalid product error", err, KindOf(err))
	}
	return product.Code()
}

// longMountOptions is a valid option list exactly n characters long.
func longMountOptions(n int) string {
	return "clientaddr=" + strings.Repeat("a", n-len("clientaddr="))
}

// A storage definition the agent would refuse to mount is refused when it is
// created or probed, including what the server's own older checks let through.
func TestValidateStorageRefusesWhatTheAgentRefusesToMount(t *testing.T) {
	nfs := func(export, options string) *store.Storage {
		return &store.Storage{Name: "nfs1", Type: proto.StorageNFS, Export: export, MountOptions: options, Path: "/mnt/gpuworks/nfs1"}
	}
	for _, tc := range []struct {
		name    string
		row     *store.Storage
		wantErr string // "" = accepted
	}{
		{"a plain definition", nfs("nfs.example.internal:/export/models", "vers=4.2,rsize=1048576"), ""},
		{"no options", nfs("10.0.0.5:/export", ""), ""},
		{"an ipv6 host", nfs("[fe80::1]:/srv", "rw,noatime"), ""},
		{"a shell metacharacter in the options", nfs("h:/x", "rw;reboot"), messages.ErrorStorageOptionsInvalid},
		{"a space in the options", nfs("h:/x", "rw noatime"), messages.ErrorStorageOptionsInvalid},
		// Accepted by the old server check, refused by the agent at mount time.
		{"an option the agent does not allow", nfs("h:/x", "rw,suid"), messages.ErrorStorageOptionsInvalid},
		{"an unknown option", nfs("h:/x", "bogus=1"), messages.ErrorStorageOptionsInvalid},
		{"an empty value", nfs("h:/x", "vers="), messages.ErrorStorageOptionsInvalid},
		{"an empty item", nfs("h:/x", "rw,,noatime"), messages.ErrorStorageOptionsInvalid},
		{"ro and rw", nfs("h:/x", "ro,rw"), messages.ErrorStorageOptionsInvalid},
		{"conflicting values", nfs("h:/x", "vers=3,vers=4"), messages.ErrorStorageOptionsInvalid},
		{"a control character in the options", nfs("h:/x", "rw,sec=sys\nnoatime"), messages.ErrorStorageOptionsInvalid},
		{"an export without a host", nfs("/export", ""), messages.ErrorStorageExportInvalid},
		{"an export without a path", nfs("no-colon", ""), messages.ErrorStorageExportInvalid},
		{"an export that is not absolute", nfs("host:export", ""), messages.ErrorStorageExportInvalid},
		{"an export that looks like an option", nfs("-o:/x", ""), messages.ErrorStorageExportInvalid},
		{"a control character in the export", nfs("host:/a\x7f", ""), messages.ErrorStorageExportInvalid},
		{"a shell metacharacter in the export", nfs("host:/a;reboot", ""), messages.ErrorStorageExportInvalid},
	} {
		err := ValidateStorage(tc.row)
		if tc.wantErr == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted, want %s", tc.name, tc.wantErr)
			continue
		}
		if got := storageRefusalCode(t, err); got != tc.wantErr {
			t.Errorf("%s: code = %s, want %s", tc.name, got, tc.wantErr)
		}
		// Whatever the server refuses here is, by construction, what the rule
		// both ends share refuses.
		if _, optErr := storagerules.ValidateMountOptions(tc.row.MountOptions); tc.wantErr == messages.ErrorStorageOptionsInvalid && optErr == nil {
			t.Errorf("%s: the shared rule accepts the options", tc.name)
		}
		if exportErr := storagerules.ValidateExport(tc.row.Export); tc.wantErr == messages.ErrorStorageExportInvalid && exportErr == nil {
			t.Errorf("%s: the shared rule accepts the export", tc.name)
		}
	}
}

// Submitted options longer than the storages column holds
// (MaxMountOptionsLen) are refused, a rule of its own: the agent mounts and
// probes them, so a storage saved before the limit keeps mounting, and the
// whole-row check a PATCH runs does not apply it (ADR 0116 decision 2).
func TestValidateStorageRefusesOptionsLongerThanTheColumn(t *testing.T) {
	nfs := func(options string) *store.Storage {
		return &store.Storage{Name: "nfs1", Type: proto.StorageNFS, Export: "10.0.0.5:/export", MountOptions: options, Path: "/mnt/gpuworks/nfs1"}
	}
	if err := ValidateSubmittedMountOptions(nfs(longMountOptions(storagerules.MaxMountOptionsLen))); err != nil {
		t.Fatalf("options as long as the column: %v", err)
	}
	long := longMountOptions(storagerules.MaxMountOptionsLen + 1)
	err := ValidateSubmittedMountOptions(nfs(long))
	if err == nil {
		t.Fatalf("options of %d characters accepted", len(long))
	}
	if got := storageRefusalCode(t, err); got != messages.ErrorStorageOptionsInvalid {
		t.Fatalf("options of %d characters: code = %s, want %s", len(long), got, messages.ErrorStorageOptionsInvalid)
	}
	if _, err := storagerules.ValidateMountOptions(long); err != nil {
		t.Fatalf("the agent's rule refuses the options a legacy storage has: %v", err)
	}
}

// The rules of a row, in the order they are checked: each row breaks the rule
// named and the ones after it.
func TestValidateStorageRefusals(t *testing.T) {
	relative := map[string]any{"path": "relative"}
	for _, tc := range []struct {
		name string
		row  store.Storage
		want storageRefused
	}{
		{"name", store.Storage{Name: "-a", Type: "tape"},
			storageRefused{KindInvalid, messages.ErrorStorageNameInvalid, "storage name must be 1-63 lowercase letters, digits or hyphens", map[string]any{"name": "-a"}}},
		{"long name", store.Storage{Name: strings.Repeat("a", 64), Type: "tape"},
			storageRefused{KindInvalid, messages.ErrorStorageNameInvalid, "storage name must be 1-63 lowercase letters, digits or hyphens", map[string]any{"name": strings.Repeat("a", 64)}}},
		{"type", store.Storage{Name: "a", Type: "tape", Path: "relative"},
			storageRefused{KindInvalid, messages.ErrorStorageTypeInvalid, "type must be local, nfs, nfs_cache or shared_dir", map[string]any{"type": "tape"}}},
		{"export", store.Storage{Name: "a", Type: proto.StorageNFSCache, MountOptions: "suid", Path: "relative"},
			storageRefused{KindInvalid, messages.ErrorStorageExportInvalid, "export must be host:/path", map[string]any{"export": ""}}},
		{"options", store.Storage{Name: "a", Type: proto.StorageNFS, Export: "h:/x", MountOptions: "suid", Path: "relative"},
			storageRefused{KindInvalid, messages.ErrorStorageOptionsInvalid,
				`mount options must be a comma separated list of allowed options: mount options are not allowed: mount option "suid" is not allowed`,
				map[string]any{"detail": `mount options are not allowed: mount option "suid" is not allowed`}}},
		{"path", store.Storage{Name: "a", Type: proto.StorageLocal, Path: "relative", CachePath: "/", CacheMaxBytes: -1},
			storageRefused{KindInvalid, messages.ErrorStoragePathInvalid, "paths must be absolute", relative}},
		{"path form", store.Storage{Name: "a", Type: proto.StorageLocal, Path: "/a/../b", CachePath: "relative", CacheMaxBytes: -1},
			storageRefused{KindInvalid, messages.ErrorStoragePathInvalid, "storage paths cannot contain . or .. path components", map[string]any{"path": "/a/../b"}}},
		{"cache path", store.Storage{Name: "a", Type: proto.StorageLocal, CachePath: "relative", CacheMaxBytes: -1},
			storageRefused{KindInvalid, messages.ErrorStoragePathInvalid, "paths must be absolute", relative}},
		{"shared directory", store.Storage{Name: "a", Type: proto.StorageSharedDir, CacheMaxBytes: -1},
			storageRefused{KindInvalid, messages.ErrorStoragePathRequired, "a shared directory needs its path", nil}},
		{"local directory", store.Storage{Name: "a", Type: proto.StorageLocal, CacheMaxBytes: -1},
			storageRefused{KindInvalid, messages.ErrorStoragePathRequired, "a local storage needs its directory", nil}},
		{"cache limit", store.Storage{Name: "a", Type: proto.StorageLocal, Path: "/a", CacheMaxBytes: -1},
			storageRefused{KindInvalid, messages.ErrorStorageCacheLimitNegative, "cache_max_bytes must be non-negative", nil}},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.want.check(t, ValidateStorage(&tc.row)) })
	}
	// What only a submitted value has to pass, a stored one may break, and an
	// NFS storage may leave its path out.
	for _, row := range []store.Storage{
		{Name: "a", Type: proto.StorageLocal, Path: "/etc/x"},
		{Name: "a", Type: proto.StorageNFS, Export: "h:/x", MountOptions: longMountOptions(storagerules.MaxMountOptionsLen + 1)},
	} {
		if err := ValidateStorage(&row); err != nil {
			t.Errorf("%+v refused: %v", row, err)
		}
	}
	if err := ValidateSubmittedMountOptions(&store.Storage{Type: proto.StorageSharedDir, MountOptions: "bogus"}); err != nil {
		t.Errorf("the options of a storage that is not mounted were checked: %v", err)
	}
}

// The denied directories are the caller's; the first bad path is named, the
// storage's own before those of its targets.
func TestValidateStoragePaths(t *testing.T) {
	denied := []string{"/opt/gpuworks"}
	const text = "operating-system directories cannot be used as storage"
	storageRefused{KindInvalid, messages.ErrorStoragePathDenied, text, map[string]any{"path": "/opt/gpuworks/cache"}}.check(t,
		ValidateStoragePaths(&store.Storage{Path: "/srv/a", CachePath: "/opt/gpuworks/cache"}, []store.StorageNode{{Path: "/a/./b"}}, denied))
	storageRefused{KindInvalid, messages.ErrorStoragePathInvalid, "storage paths cannot contain . or .. path components", map[string]any{"path": "/a/./b"}}.check(t,
		ValidateStoragePaths(&store.Storage{}, []store.StorageNode{{}, {CachePath: "/a/./b"}}, denied))
	storageRefused{KindInvalid, messages.ErrorStoragePathDenied, text, map[string]any{"path": "/opt/gpuworks"}}.check(t,
		ValidateStoragePaths(&store.Storage{}, []store.StorageNode{{Path: "/opt/gpuworks"}}, denied))
	if err := ValidateStoragePaths(&store.Storage{Path: "/etc/x"}, []store.StorageNode{{Path: "/srv/a"}, {}}, denied); err != nil {
		t.Errorf("paths outside the denied directories refused: %v", err)
	}
}

func TestStorageTargets(t *testing.T) {
	limit, negative := int64(7), int64(-1)
	f := newStorageAddFake()
	got, err := StorageTargets(f, []dto.StorageTarget{
		{NodeUUID: " node-2 ", Path: " /a ", CachePath: " /b ", CacheMaxBytes: &limit, Existing: true, OverrideOnly: true},
		{LabelKey: " pool ", LabelValue: " a "},
		{LabelKey: "pool"},
	})
	want := []store.StorageNode{
		{NodeID: 2, Path: "/a", CachePath: "/b", CacheMaxBytes: &limit, Existing: true, OverrideOnly: true},
		{LabelKey: "pool", LabelValue: "a"},
		{LabelKey: "pool"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("targets = %+v, %v, want %+v", got, err, want)
	}
	f.wantCalls(t, "node node-2")

	refused := func(text string, params map[string]any) storageRefused {
		return storageRefused{KindInvalid, messages.ErrorStorageTargetsRequired, text, params}
	}
	const noNode = "node overrides require a node"
	for _, tc := range []struct {
		name  string
		in    []dto.StorageTarget
		want  storageRefused
		calls []string
	}{
		{"cache limit", []dto.StorageTarget{{NodeUUID: "nobody", LabelKey: "pool", CacheMaxBytes: &negative}},
			storageRefused{KindInvalid, messages.ErrorStorageCacheLimitNegative, "cache_max_bytes must be non-negative", nil}, nil},
		{"node and label", []dto.StorageTarget{{NodeUUID: "nobody", LabelKey: "pool"}}, refused("a target must name either a node or a label", nil), nil},
		{"node and label value", []dto.StorageTarget{{NodeUUID: "nobody", LabelValue: "a"}}, refused("a target must name either a node or a label", nil), nil},
		{"label override only", []dto.StorageTarget{{LabelKey: "pool", OverrideOnly: true}}, refused(noNode, nil), nil},
		{"label path", []dto.StorageTarget{{LabelKey: "pool", Path: "relative"}}, refused(noNode, nil), nil},
		{"label cache path", []dto.StorageTarget{{LabelKey: "pool", CachePath: "/a"}}, refused(noNode, nil), nil},
		{"label cache limit", []dto.StorageTarget{{LabelKey: "pool", CacheMaxBytes: &limit}}, refused(noNode, nil), nil},
		{"label existing mount", []dto.StorageTarget{{Existing: true}}, refused(noNode, nil), nil},
		{"neither", []dto.StorageTarget{{NodeUUID: " "}}, refused("a target needs a node or a label", nil), nil},
		{"label value alone", []dto.StorageTarget{{LabelValue: "a"}}, refused("a target needs a node or a label", nil), nil},
		{"unknown node", []dto.StorageTarget{{NodeUUID: " nobody ", Path: "relative"}}, refused("unknown node nobody", map[string]any{"node": "nobody"}), []string{"node nobody"}},
		{"node twice", []dto.StorageTarget{{NodeUUID: "node-1"}, {NodeUUID: "node-1", Path: "relative"}},
			refused("a node may appear only once in targets", map[string]any{"node": "node-1"}), []string{"node node-1", "node node-1"}},
		{"path", []dto.StorageTarget{{NodeUUID: "node-1", Path: "relative"}},
			storageRefused{KindInvalid, messages.ErrorStoragePathInvalid, "paths must be absolute", map[string]any{"path": "relative"}}, []string{"node node-1"}},
		{"cache path", []dto.StorageTarget{{NodeUUID: "node-1", Path: "/a", CachePath: "b"}},
			storageRefused{KindInvalid, messages.ErrorStoragePathInvalid, "paths must be absolute", map[string]any{"path": "b"}}, []string{"node node-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageAddFake()
			got, err := StorageTargets(f, tc.in)
			tc.want.check(t, err)
			if got != nil {
				t.Fatalf("refused targets answered %+v", got)
			}
			f.wantCalls(t, tc.calls...)
		})
	}
	// A node that cannot be read is told as one that does not exist.
	f = newStorageAddFake()
	f.errs["node node-1"] = errLifecycleDisk
	_, err = StorageTargets(f, []dto.StorageTarget{{NodeUUID: "node-1"}})
	refused("unknown node node-1", map[string]any{"node": "node-1"}).check(t, err)
}
