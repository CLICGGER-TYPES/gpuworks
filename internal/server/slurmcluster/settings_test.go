package slurmcluster

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

const (
	reasonLogin   = "must be a login name: lower case letters, digits, _ and -, starting with a letter or _"
	reasonDir     = "must be an absolute path of A-Z a-z 0-9 _ . / -"
	reasonURL     = "must look like http(s)://host[:port][/path], without a query, quotes, spaces or a trailing slash"
	reasonName    = "must be 1 to 128 bytes"
	reasonSbatch  = "must be at most 512 characters on one line"
	reasonIdle    = "must be between 1 and 86400"
	reasonPending = "must be between 30 and 86400"
	reasonSource  = "give provider_id and provider_cluster_id together"
)

func ptr[T any](v T) *T { return &v }

func TestCreateFillsTheDefaultsAndTrims(t *testing.T) {
	f := newEntryFake()
	got, err := Create(f, NewEntry{Name: " lab ", ServerURL: " https://gw// ", RunAs: " ", InstallDir: " ", ScriptDir: " "})
	if err != nil {
		t.Fatal(err)
	}
	want := Cluster{Name: "lab", ServerURL: "https://gw", RunAs: "root", InstallDir: "/var/lib/gpuworks", ScriptDir: "/opt/gpuworks-slurm",
		IdleReturnSeconds: 60, PendingTimeoutSeconds: 600}
	if len(f.written) != 1 || !reflect.DeepEqual(f.written[0], want) {
		t.Fatalf("written = %+v, want %+v", f.written, want)
	}
	f.wantCalls(t, "create")
	if got.UUID != "entry-8" || got.Name != "lab" {
		t.Fatalf("answered %+v, want the entry as stored", got)
	}
}

func TestCreateFromACloudClusterWithItsOwnSettings(t *testing.T) {
	f := newEntryFake()
	if _, err := Create(f, NewEntry{Name: "lab", ServerURL: "https://gw", RunAs: " gpusvc ", AccountUser: " svc ", InstallDir: " /data/gw ", ScriptDir: " /shared/gw ",
		SbatchArgs: " -A ai ", IdleReturnSeconds: ptr(1), PendingTimeoutSeconds: ptr(86400), ProviderID: ptr(fakeProviderID), ProviderClusterID: " ehpc-1 "}); err != nil {
		t.Fatal(err)
	}
	want := Cluster{Name: "lab", ServerURL: "https://gw", RunAs: "gpusvc", AccountUser: "svc", InstallDir: "/data/gw", ScriptDir: "/shared/gw", SbatchArgs: "-A ai",
		IdleReturnSeconds: 1, PendingTimeoutSeconds: 86400, ProviderID: ptr(fakeProviderID), ProviderClusterID: "ehpc-1"}
	if len(f.written) != 1 || !reflect.DeepEqual(f.written[0], want) {
		t.Fatalf("written = %+v, want %+v", f.written, want)
	}
	f.wantCalls(t, "provider", "create")
}

// Every refusal of a setting, each with all the later ones wrong too, so the
// order of the checks shows. None writes.
func TestCreateRefusesASettingThatCannotBeUsed(t *testing.T) {
	wrong := func() NewEntry {
		return NewEntry{Name: " ", ServerURL: "gw", RunAs: "Bad User", InstallDir: "x", ScriptDir: "/opt/../etc", AccountUser: "Root!",
			SbatchArgs: "-A x\n--wrap=evil", IdleReturnSeconds: ptr(0), PendingTimeoutSeconds: ptr(29)}
	}
	// Each step mends what the one before it was refused for.
	steps := []struct {
		field, reason string
		mend          func(*NewEntry)
	}{
		{"name", reasonName, func(*NewEntry) {}},
		{"name", reasonName, func(e *NewEntry) { e.Name = strings.Repeat("n", 129) }},
		{"server_url", reasonURL, func(e *NewEntry) { e.Name = strings.Repeat("n", 128) }},
		{"run_as", reasonLogin, func(e *NewEntry) { e.ServerURL = "https://gw" }},
		{"install_dir", reasonDir, func(e *NewEntry) { e.RunAs = "root" }},
		{"script_dir", "must not contain ..", func(e *NewEntry) { e.InstallDir = "/data/gw" }},
		{"account_user", reasonLogin, func(e *NewEntry) { e.ScriptDir = "/shared/gw" }},
		{"account_user", reasonLogin, func(e *NewEntry) { e.AccountUser = strings.Repeat("a", 33) }},
		{"sbatch_args", reasonSbatch, func(e *NewEntry) { e.AccountUser = strings.Repeat("a", 32) }},
		{"sbatch_args", reasonSbatch, func(e *NewEntry) { e.SbatchArgs = strings.Repeat("a", 513) }},
		{"idle_return_seconds", reasonIdle, func(e *NewEntry) { e.SbatchArgs = strings.Repeat("a", 512) }},
		{"idle_return_seconds", reasonIdle, func(e *NewEntry) { e.IdleReturnSeconds = ptr(86401) }},
		{"pending_timeout_seconds", reasonPending, func(e *NewEntry) { e.IdleReturnSeconds = ptr(86400) }},
		{"pending_timeout_seconds", reasonPending, func(e *NewEntry) { e.PendingTimeoutSeconds = ptr(86401) }},
	}
	entry := wrong()
	for _, step := range steps {
		step.mend(&entry)
		f := newEntryFake()
		_, err := Create(f, entry)
		wantInvalid(t, err, step.field, step.reason)
		f.wantCalls(t)
	}
	entry.PendingTimeoutSeconds = ptr(30)
	if _, err := Create(newEntryFake(), entry); err != nil {
		t.Fatalf("with every setting mended: %v", err)
	}
}

// The cloud cluster is judged, and its account read, before the settings:
// these entries have no name either.
func TestCreateRefusesACloudClusterThatIsNotOne(t *testing.T) {
	for _, tc := range []struct {
		name          string
		req           NewEntry
		field, reason string
		calls         []string
	}{
		{"an account alone", NewEntry{ProviderID: ptr(fakeProviderID), ProviderClusterID: "  "}, "provider_cluster_id", reasonSource, nil},
		{"a cluster alone", NewEntry{ProviderClusterID: "ehpc-1"}, "provider_cluster_id", reasonSource, nil},
		{"an unknown account", NewEntry{ProviderID: ptr(uint(99)), ProviderClusterID: "ehpc-1"}, "provider_id", "no such cloud account", []string{"provider"}},
		{"a known account, then the name", NewEntry{ProviderID: ptr(fakeProviderID), ProviderClusterID: "ehpc-1"}, "name", reasonName, []string{"provider"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEntryFake()
			_, err := Create(f, tc.req)
			wantInvalid(t, err, tc.field, tc.reason)
			f.wantCalls(t, tc.calls...)
		})
	}
}

func TestCreateStoreAnswers(t *testing.T) {
	req := NewEntry{Name: " lab ", ServerURL: "https://gw", ProviderID: ptr(fakeProviderID), ProviderClusterID: " ehpc-1 "}
	create := func(call string, err error) (*entryFake, error) {
		f := newEntryFake()
		f.fail[call] = err
		_, got := Create(f, req)
		if len(f.written) != 0 {
			t.Fatalf("a refused entry was written: %+v", f.written)
		}
		return f, got
	}
	f, err := create("provider", errDisk)
	wantFailure(t, err, KindInternal, errDisk)
	f.wantCalls(t, "provider")
	f, err = create("create", errDisk)
	wantFailure(t, err, KindInternal, errDisk)
	f.wantCalls(t, "provider", "create")
	_, err = create("create", slurmmodel.ErrNameTaken)
	wantRefusal(t, err, KindConflict, messages.ErrorSlurmClusterNameTaken, "another Slurm cluster is named lab", map[string]any{"name": "lab"})
	_, err = create("create", slurmmodel.ErrSourceTaken)
	wantRefusal(t, err, KindConflict, messages.ErrorSlurmClusterSourceTaken, "an entry for this cluster already exists", map[string]any{"cluster": "ehpc-1"})
}

func TestEditChangesWhatIsSentAndSaysWhat(t *testing.T) {
	for _, tc := range []struct {
		name    string
		req     Changes
		changed []string
		want    func(*Cluster)
	}{
		{"nothing", Changes{}, []string{}, func(*Cluster) {}},
		{"the same values", Changes{Name: ptr(" hpc "), SbatchArgs: ptr("-A ai"), IdleReturnSeconds: ptr(60)}, []string{}, func(*Cluster) {}},
		{"everything", Changes{Name: ptr(" lab "), AccountUser: ptr(" svc "), SbatchArgs: ptr(""), IdleReturnSeconds: ptr(1), PendingTimeoutSeconds: ptr(30)},
			[]string{"account_user", "idle_return_seconds", "name", "pending_timeout_seconds", "sbatch_args"}, func(c *Cluster) {
				c.Name, c.AccountUser, c.SbatchArgs, c.IdleReturnSeconds, c.PendingTimeoutSeconds = "lab", "svc", "", 1, 30
			}},
		{"one", Changes{PendingTimeoutSeconds: ptr(86400)}, []string{"pending_timeout_seconds"}, func(c *Cluster) { c.PendingTimeoutSeconds = 86400 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEntryFake()
			want := f.entry
			tc.want(&want)
			got, changed, err := Edit(f, fakeEntryUUID, tc.req)
			if err != nil {
				t.Fatal(err)
			}
			if changed == nil || !slices.Equal(changed, tc.changed) {
				t.Fatalf("changed = %#v, want %#v", changed, tc.changed)
			}
			if !reflect.DeepEqual(got, want) || len(f.written) != 1 || !reflect.DeepEqual(f.written[0], want) {
				t.Fatalf("answered %+v after writing %+v, want %+v", got, f.written, want)
			}
			// An edit that changes nothing is written all the same.
			f.wantCalls(t, "by uuid", "update")
		})
	}
}

// An edit is judged as the entry would be, so what it does not send, and what
// it cannot, is judged too. None of the refused writes.
func TestEditRefusals(t *testing.T) {
	badURL := func(f *entryFake) { f.entry.ServerURL = "gw" }
	for _, tc := range []struct {
		name          string
		stored        func(*entryFake)
		req           Changes
		field, reason string
	}{
		{"name first", badURL, Changes{Name: ptr(" "), AccountUser: ptr("Bad User")}, "name", reasonName},
		{"a stored server URL", badURL, Changes{AccountUser: ptr("Bad User")}, "server_url", reasonURL},
		{"account user", nil, Changes{AccountUser: ptr("Bad User"), SbatchArgs: ptr("a\nb")}, "account_user", reasonLogin},
		{"sbatch arguments", nil, Changes{SbatchArgs: ptr("a\nb"), IdleReturnSeconds: ptr(0)}, "sbatch_args", reasonSbatch},
		{"idle return", nil, Changes{IdleReturnSeconds: ptr(0), PendingTimeoutSeconds: ptr(0)}, "idle_return_seconds", reasonIdle},
		{"pending timeout", nil, Changes{PendingTimeoutSeconds: ptr(0)}, "pending_timeout_seconds", reasonPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEntryFake()
			if tc.stored != nil {
				tc.stored(f)
			}
			_, _, err := Edit(f, fakeEntryUUID, tc.req)
			wantInvalid(t, err, tc.field, tc.reason)
			f.wantCalls(t, "by uuid")
		})
	}
}

func TestEditStoreAnswers(t *testing.T) {
	edit := func(uuid, call string, err error) (*entryFake, error) {
		f := newEntryFake()
		if call != "" {
			f.fail[call] = err
		}
		_, _, got := Edit(f, uuid, Changes{Name: ptr(" lab ")})
		if len(f.written) != 0 {
			t.Fatalf("a refused edit was written: %+v", f.written)
		}
		return f, got
	}
	f, err := edit("missing", "", nil)
	wantFailure(t, err, KindNotFound, slurmmodel.ErrNotFound)
	f.wantCalls(t, "by uuid")
	f, err = edit(fakeEntryUUID, "by uuid", errDisk)
	wantFailure(t, err, KindInternal, errDisk)
	f.wantCalls(t, "by uuid")
	f, err = edit(fakeEntryUUID, "update", errDisk)
	wantFailure(t, err, KindInternal, errDisk)
	f.wantCalls(t, "by uuid", "update")
	// Deleted between the read and the write.
	_, err = edit(fakeEntryUUID, "update", slurmmodel.ErrNotFound)
	wantFailure(t, err, KindNotFound, slurmmodel.ErrNotFound)
	_, err = edit(fakeEntryUUID, "update", slurmmodel.ErrNameTaken)
	wantRefusal(t, err, KindConflict, messages.ErrorSlurmClusterNameTaken, "another Slurm cluster is named lab", map[string]any{"name": "lab"})
}
