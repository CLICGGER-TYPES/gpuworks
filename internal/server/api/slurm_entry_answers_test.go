package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	slurmEntriesPath     = "/api/v1/slurm/clusters"
	slurmEntryUnreadable = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
	slurmTokenUnknown    = `{"code":"NOT_FOUND","error":"unknown or revoked enrollment token"}`
	// slurmBadServerURL is what the scripts say of a server URL they cannot
	// carry.
	slurmBadServerURL = "must look like http(s)://host[:port][/path], without a query, quotes, spaces or a trailing slash"
)

// slurmRefusal is the whole body of an entry refused for one field.
func slurmRefusal(field, reason string) string {
	return `{"code":"SLURM_CLUSTER_INVALID","error":"` + field + `: ` + reason + `","params":{"field":"` + field + `","reason":"` + reason + `"}}`
}

func wantSlurmAnswer(t *testing.T, rec *httptest.ResponseRecorder, asked string, status int, answer string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
		t.Fatalf("%s = %d %s\nwant %d %s", asked, rec.Code, rec.Body, status, answer)
	}
}

// failSlurmWrites fails every insert and update of a Slurm entry while
// *failing is set.
func failSlurmWrites(t *testing.T, st *store.Store, failing *bool) {
	t.Helper()
	const name = "test:slurm_entry_write_failure"
	fail := func(tx *gorm.DB) {
		if *failing && tx.Statement.Table == "slurm_clusters" {
			_ = tx.AddError(errors.New("injected write failure"))
		}
	}
	callbacks := st.DB().Callback()
	if err := errors.Join(
		callbacks.Create().Before("gorm:create").Register(name, fail),
		callbacks.Update().Before("gorm:update").Register(name, fail),
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = errors.Join(callbacks.Create().Remove(name), callbacks.Update().Remove(name)) })
}

// The checks of a new entry in their order: each body mends what the one
// before it was refused for and leaves every later field wrong.
func TestCreateSlurmClusterRefusalOrder(t *testing.T) {
	rig := newTokenRig(t)
	acct := &store.Provider{Name: "ali", Kind: "aliyun"}
	if err := rig.st.DB().Create(acct).Error; err != nil {
		t.Fatal(err)
	}
	const (
		both    = "give provider_id and provider_cluster_id together"
		account = "must be a login name: lower case letters, digits, _ and -, starting with a letter or _"
		badDir  = "must be an absolute path of A-Z a-z 0-9 _ . / -"
	)
	pending := `"pending_timeout_seconds":29`
	idle := `"idle_return_seconds":0,` + pending
	args := `"sbatch_args":"a\nb",` + idle
	user := `"account_user":"Bad User",` + args
	script := `"script_dir":"x",` + user
	install := `"install_dir":"x",` + script
	runAs := `"run_as":"Bad User",` + install
	server := `"server_url":"gw",` + runAs
	named := `"name":"n",`
	served := named + `"server_url":"https://gw",`
	source := `"provider_id":` + jsonUint(acct.ID) + `,"provider_cluster_id":" ehpc-1 ",`
	for _, tc := range []struct{ body, field, reason string }{
		{`"provider_id":` + jsonUint(acct.ID+100) + `,"provider_cluster_id":"  ",` + server, "provider_cluster_id", both},
		{`"provider_cluster_id":"ehpc-1",` + server, "provider_cluster_id", both},
		{`"provider_id":` + jsonUint(acct.ID+100) + `,"provider_cluster_id":"ehpc-1",` + server, "provider_id", "no such cloud account"},
		{source + `"name":"  ",` + server, "name", "must be 1 to 128 bytes"},
		{source + `"name":"` + strings.Repeat("n", 129) + `",` + server, "name", "must be 1 to 128 bytes"},
		{source + named + server, "server_url", slurmBadServerURL},
		{served + runAs, "run_as", account},
		{served + install, "install_dir", badDir},
		{served + script, "script_dir", badDir},
		{served + user, "account_user", account},
		{served + args, "sbatch_args", "must be at most 512 characters on one line"},
		{served + `"sbatch_args":"` + strings.Repeat("a", 513) + `",` + idle, "sbatch_args", "must be at most 512 characters on one line"},
		{served + idle, "idle_return_seconds", "must be between 1 and 86400"},
		{served + `"idle_return_seconds":86401,` + pending, "idle_return_seconds", "must be between 1 and 86400"},
		{served + pending, "pending_timeout_seconds", "must be between 30 and 86400"},
		{served + `"pending_timeout_seconds":86401`, "pending_timeout_seconds", "must be between 30 and 86400"},
	} {
		body := "{" + tc.body + "}"
		wantSlurmAnswer(t, rig.do(rig.session, http.MethodPost, slurmEntriesPath, body), body, http.StatusBadRequest, slurmRefusal(tc.field, tc.reason))
	}
	if n := countRows(t, rig, &store.SlurmCluster{}); n != 0 {
		t.Fatalf("refused entries left %d rows", n)
	}
}

// What a new entry stores: every text trimmed, the server URL without its
// trailing slashes, a blank field at its default, the bounds themselves
// taken.
func TestCreateSlurmClusterStoresTrimmedSettingsAndDefaults(t *testing.T) {
	rig := newTokenRig(t)
	name := strings.Repeat("n", 128)
	for _, body := range []string{
		`{"name":" ` + name + ` ","server_url":" https://gw// ","run_as":" ","install_dir":" ","script_dir":" ","account_user":" svc ","sbatch_args":" -A ai ","idle_return_seconds":1,"pending_timeout_seconds":30}`,
		`{"name":"top","server_url":"https://gw","run_as":" gpusvc ","install_dir":" /data/gw ","script_dir":" /shared/gw ","sbatch_args":"` + strings.Repeat("a", 512) + `","idle_return_seconds":86400,"pending_timeout_seconds":86400}`,
	} {
		if rec := rig.do(rig.session, http.MethodPost, slurmEntriesPath, body); rec.Code != http.StatusCreated {
			t.Fatalf("create %s = %d %s", body, rec.Code, rec.Body)
		}
	}
	rows, err := rig.st.SlurmClusters()
	if err != nil || len(rows) != 2 {
		t.Fatalf("entries = %d, %v", len(rows), err)
	}
	if c := rows[0]; c.Name != name || c.ServerURL != "https://gw" || c.RunAs != store.SlurmDefaultRunAs || c.InstallDir != store.SlurmDefaultInstallDir ||
		c.ScriptDir != store.SlurmDefaultScriptDir || c.AccountUser != "svc" || c.SbatchArgs != "-A ai" || c.IdleReturnSeconds != 1 || c.PendingTimeoutSeconds != 30 ||
		c.ProviderID != nil || c.ProviderClusterID != "" {
		t.Fatalf("first entry = %+v", c)
	}
	if c := rows[1]; c.RunAs != "gpusvc" || c.InstallDir != "/data/gw" || c.ScriptDir != "/shared/gw" || len(c.SbatchArgs) != 512 ||
		c.IdleReturnSeconds != 86400 || c.PendingTimeoutSeconds != 86400 {
		t.Fatalf("second entry = %+v", c)
	}
}

// A name and a cloud cluster are each one entry's, the name judged first; an
// account that cannot be read and a failed write are server failures.
func TestCreateSlurmClusterConflictsAndStoreFailures(t *testing.T) {
	rig := newTokenRig(t)
	acct := &store.Provider{Name: "ali", Kind: "aliyun"}
	if err := rig.st.DB().Create(acct).Error; err != nil {
		t.Fatal(err)
	}
	body := func(name string) string {
		return `{"name":" ` + name + ` ","server_url":"https://gw","provider_id":` + jsonUint(acct.ID) + `,"provider_cluster_id":" ehpc-1 "}`
	}
	create := func(body string) *httptest.ResponseRecorder {
		return rig.do(rig.session, http.MethodPost, slurmEntriesPath, body)
	}
	if rec := create(body("one")); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	wantSlurmAnswer(t, create(body("one")), "the same name and cluster", http.StatusConflict,
		`{"code":"SLURM_CLUSTER_NAME_TAKEN","error":"another Slurm cluster is named one","params":{"name":"one"}}`)
	wantSlurmAnswer(t, create(body("two")), "the same cluster", http.StatusConflict,
		`{"code":"SLURM_CLUSTER_SOURCE_TAKEN","error":"an entry for this cluster already exists","params":{"cluster":"ehpc-1"}}`)

	unreadable, unwritable := true, false
	failReads(t, rig.st, "providers", &unreadable)
	failSlurmWrites(t, rig.st, &unwritable)
	// The account is read before the name is judged.
	wantSlurmAnswer(t, create(body("")), "an unreadable account", http.StatusInternalServerError, slurmEntryUnreadable)
	unreadable, unwritable = false, true
	wantSlurmAnswer(t, create(`{"name":"two","server_url":"https://gw"}`), "a failed write", http.StatusInternalServerError,
		`{"code":"INTERNAL_ERROR","error":"injected write failure"}`)
	unwritable = false
	if n := countRows(t, rig, &store.SlurmCluster{}); n != 1 {
		t.Fatalf("entries = %d, want the first alone", n)
	}
}

// An edit reads its body before it looks the entry up, looks the entry up
// before it judges the settings, and judges the whole entry as it would be,
// the parts an edit cannot change included.
func TestUpdateSlurmClusterRefusalAnswers(t *testing.T) {
	rig := newTokenRig(t)
	uuid, _, _ := createSlurm(t, rig, slurmCreateBody)
	put := func(uuid, body string) *httptest.ResponseRecorder {
		return rig.do(rig.session, http.MethodPut, slurmEntriesPath+"/"+uuid, body)
	}
	if rec := put("missing", `{"nope":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("an unknown field for a missing entry = %d %s", rec.Code, rec.Body)
	}
	wantSlurmAnswer(t, put("missing", `{"name":""}`), "a missing entry", http.StatusNotFound, lifecycleMissing)
	for _, tc := range []struct{ body, field, reason string }{
		{`{"name":" ","account_user":"Bad User","sbatch_args":"a\nb","idle_return_seconds":0,"pending_timeout_seconds":0}`, "name", "must be 1 to 128 bytes"},
		{`{"account_user":"Bad User","sbatch_args":"a\nb","idle_return_seconds":0,"pending_timeout_seconds":0}`, "account_user",
			"must be a login name: lower case letters, digits, _ and -, starting with a letter or _"},
		{`{"sbatch_args":"a\nb","idle_return_seconds":0,"pending_timeout_seconds":0}`, "sbatch_args", "must be at most 512 characters on one line"},
		{`{"idle_return_seconds":0,"pending_timeout_seconds":0}`, "idle_return_seconds", "must be between 1 and 86400"},
		{`{"pending_timeout_seconds":0}`, "pending_timeout_seconds", "must be between 30 and 86400"},
	} {
		wantSlurmAnswer(t, put(uuid, tc.body), tc.body, http.StatusBadRequest, slurmRefusal(tc.field, tc.reason))
	}
	old, err := rig.st.CreateSlurmCluster(store.SlurmCluster{Name: "old", ServerURL: "gw", RunAs: "root", InstallDir: "/a", ScriptDir: "/b",
		IdleReturnSeconds: 60, PendingTimeoutSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	wantSlurmAnswer(t, put(old.UUID, `{"name":"older"}`), "an entry whose server URL is refused", http.StatusBadRequest, slurmRefusal("server_url", slurmBadServerURL))
	wantSlurmAnswer(t, put(uuid, `{"name":" old "}`), "another entry's name", http.StatusConflict,
		`{"code":"SLURM_CLUSTER_NAME_TAKEN","error":"another Slurm cluster is named old","params":{"name":"old"}}`)

	unreadable, unwritable := true, false
	failReads(t, rig.st, "slurm_clusters", &unreadable)
	failSlurmWrites(t, rig.st, &unwritable)
	wantSlurmAnswer(t, put(uuid, `{"name":""}`), "an unreadable entry", http.StatusInternalServerError, slurmEntryUnreadable)
	unreadable, unwritable = false, true
	wantSlurmAnswer(t, put(uuid, `{"name":"new"}`), "a failed write", http.StatusInternalServerError,
		`{"code":"INTERNAL_ERROR","error":"injected write failure"}`)
	unwritable = false
	if c, err := rig.st.SlurmClusterByUUID(uuid); err != nil || c.Name != "hpc" || c.SbatchArgs != "-A ai --time=7-0" || c.IdleReturnSeconds != 60 || c.PendingTimeoutSeconds != 600 {
		t.Fatalf("refused edits left the entry %+v, %v", c, err)
	}
}

// The setup commands and the scripts of an entry that is missing, unreadable,
// or whose settings the scripts cannot carry. The last still counts as its
// setup having been fetched.
func TestSlurmScriptFailureAnswers(t *testing.T) {
	rig := newTokenRig(t)
	get := func(path string) *httptest.ResponseRecorder { return rig.do(rig.session, http.MethodGet, path, "") }
	for _, path := range []string{"/setup", "/script"} {
		wantSlurmAnswer(t, get(slurmEntriesPath+"/missing"+path), path+" of a missing entry", http.StatusNotFound, lifecycleMissing)
	}
	for _, name := range []string{"setup.sh", "check.sh"} {
		wantSlurmAnswer(t, get("/slurm/"+name+"?token=nope"), name+" by an unknown token", http.StatusNotFound, slurmTokenUnknown)
	}

	old, err := rig.st.CreateSlurmCluster(store.SlurmCluster{Name: "old", ServerURL: "gw", RunAs: "root", InstallDir: "/a", ScriptDir: "/b",
		IdleReturnSeconds: 60, PendingTimeoutSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	byToken := "?token=" + url.QueryEscape(old.Token)
	invalid := `{"code":"INTERNAL_ERROR","error":"slurmboot: ServerURL: ` + slurmBadServerURL + `"}`
	for _, path := range []string{slurmEntriesPath + "/" + old.UUID + "/script", "/slurm/check.sh" + byToken, "/slurm/setup.sh" + byToken + "&check=1"} {
		wantSlurmAnswer(t, get(path), path, http.StatusInternalServerError, invalid)
	}
	if got := waitingOf(t, rig, "old"); got["reason"] != "not_applied" {
		t.Fatalf("before the setup was fetched, waiting = %v", got)
	}
	wantSlurmAnswer(t, get("/slurm/setup.sh"+byToken), "setup.sh", http.StatusInternalServerError, invalid)
	if got := waitingOf(t, rig, "old"); got["reason"] != "joining" {
		t.Fatalf("after the setup was fetched, waiting = %v", got)
	}

	unreadable := true
	failReads(t, rig.st, "slurm_clusters", &unreadable)
	for _, path := range []string{slurmEntriesPath + "/" + old.UUID + "/setup", slurmEntriesPath + "/" + old.UUID + "/script", "/slurm/setup.sh" + byToken, "/slurm/check.sh" + byToken} {
		wantSlurmAnswer(t, get(path), path+" unreadable", http.StatusInternalServerError, slurmEntryUnreadable)
	}
}

// A one-time code decides over a token beside it, is spent whatever becomes
// of the fetch, and does not count as the setup having run: the apply that
// issued it says so itself.
func TestSlurmSetupByCodeAnswers(t *testing.T) {
	rig := newTokenRig(t)
	uuid, token, _ := createSlurm(t, rig, slurmCreateBody)
	entry, err := rig.st.SlurmClusterByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{slurm: slurmcluster.New(), d: Deps{Store: rig.st}}
	fetch := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.slurmSetupByToken(rec, httptest.NewRequest(http.MethodGet, "/slurm/setup.sh?"+query, nil))
		return rec
	}
	issue := func(id uint) string {
		t.Helper()
		code, err := h.slurm.IssueSetupCode(id)
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	wantSlurmAnswer(t, fetch("once=nope&token="+url.QueryEscape(token)), "an unknown code with a good token", http.StatusNotFound, slurmTokenUnknown)
	code := issue(entry.ID)
	if rec := fetch("once=" + code); rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "#!/bin/sh") || !strings.Contains(rec.Body.String(), token) ||
		rec.Header().Get("Content-Type") != "text/x-shellscript; charset=utf-8" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("setup by code = %d %v", rec.Code, rec.Header())
	}
	wantSlurmAnswer(t, fetch("once="+code), "a spent code", http.StatusNotFound, slurmTokenUnknown)
	if w := h.slurm.Waiting(slurmcluster.Cluster{ID: entry.ID, CreatedAt: h.slurm.Now()}, nil); w.Reason != slurmcluster.WaitingNotApplied {
		t.Fatalf("after a fetch by code, waiting = %+v", w)
	}
	wantSlurmAnswer(t, fetch("once="+issue(entry.ID+100)), "the code of a deleted entry", http.StatusNotFound, lifecycleMissing)

	unreadable := true
	failReads(t, rig.st, "slurm_clusters", &unreadable)
	code = issue(entry.ID)
	wantSlurmAnswer(t, fetch("once="+code), "an unreadable entry", http.StatusInternalServerError, slurmEntryUnreadable)
	unreadable = false
	wantSlurmAnswer(t, fetch("once="+code), "a code spent on an unreadable entry", http.StatusNotFound, slurmTokenUnknown)
}
