package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// What the manager node prints for the two removal steps, the second on a
// cluster that has nothing left to remove.
const (
	uninstallOutput  = "GWKS_SLURM step=precheck status=ok cluster=demo\nGWKS_SLURM step=uninstall_agents status=ok interval=300\nGWKS_SLURM step=done status=ok\n"
	removeNoopOutput = "GWKS_SLURM step=precheck status=ok cluster=demo\nGWKS_SLURM step=remove status=noop\nGWKS_SLURM step=done status=ok\n"
	unreachedServer  = "GWKS_SLURM step=server_reach role=controller host=ctl status=failed reason=timeout\n"
)

// commandDriver is the apply account whose manager node is handed the
// context its command runs under.
type commandDriver struct {
	*applyDriver
	command func(ctx context.Context, script string) (provider.SlurmManagerRun, error)
}

func (d *commandDriver) Name() string { return "api-slurm-command-provider" }

func (d *commandDriver) RunOnSlurmManager(ctx context.Context, _ provider.Credentials, region, clusterID, script string, timeout time.Duration) (provider.SlurmManagerRun, error) {
	d.mu.Lock()
	d.runs = append(d.runs, applyRun{region, clusterID, script, timeout})
	d.mu.Unlock()
	return d.command(ctx, script)
}

// serverLog is what the server logged, readable while it still logs.
type serverLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *serverLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *serverLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type commandRig struct {
	*applyRig
	drv *commandDriver
	log *serverLog
}

func newCommandRig(t *testing.T) *commandRig {
	t.Helper()
	drv := &commandDriver{applyDriver: &applyDriver{}}
	rig := &commandRig{applyRig: newApplyRigFor(t, drv.applyDriver, drv), drv: drv, log: &serverLog{}}
	// The same server again, with a log.
	box, err := auth.NewSecretbox(t.Name())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("slurm-apply-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rig.h = Router(Deps{Store: rig.st, Providers: provider.NewService(rig.st, box), AuthSigner: signer, Log: slog.New(slog.NewTextHandler(rig.log, nil))})
	return rig
}

func (r *commandRig) prints(output string) {
	r.drv.command = func(context.Context, string) (provider.SlurmManagerRun, error) {
		return provider.SlurmManagerRun{ManagerInstance: "i-mgr", Output: output}, nil
	}
}

func (r *commandRig) operate(uuid, operation, body string) *httptest.ResponseRecorder {
	return r.do(r.session, http.MethodPost, slurmEntriesPath+"/"+uuid+"/"+operation, body)
}

// wantCodeDead checks that the one-time URL of the last command serves
// nothing any more.
func (r *commandRig) wantCodeDead(after string) {
	r.t.Helper()
	path := onceURL.FindStringSubmatch(r.drv.runs[len(r.drv.runs)-1].script)
	if path == nil {
		r.t.Fatalf("%s: the command has no one-time URL", after)
	}
	wantSlurmAnswer(r.t, r.do("", http.MethodGet, path[1], ""), "the one-time URL after "+after, http.StatusNotFound, slurmTokenUnknown)
}

// slurmNotApplicable is the whole body of an operation the platform cannot
// run.
func slurmNotApplicable(reason string) string {
	return `{"code":"SLURM_APPLY_NOT_APPLICABLE","error":"the Slurm cluster cannot be set up by the platform (` + reason + `)","params":{"reason":"` + reason + `"}}`
}

const (
	applyBody  = `{"dry_run":false}`
	checkBody  = `{"dry_run":true}`
	removeBody = `{"step":"remove_check"}`
)

// An operation judges its body before it looks the entry up; applying then
// judges the revocation before the entry's source, and removing does not
// judge it at all.
func TestSlurmOperationRefusalOrder(t *testing.T) {
	rig := newTokenRig(t)
	post := func(uuid, operation, body string) *httptest.ResponseRecorder {
		return rig.do(rig.session, http.MethodPost, slurmEntriesPath+"/"+uuid+"/"+operation, body)
	}
	const step = "must be uninstall_agents or remove_check"
	wantSlurmAnswer(t, post("missing", "apply", `{}`), "a missing entry without dry_run", http.StatusBadRequest,
		slurmRefusal("dry_run", "say true to check or false to apply"))
	for _, body := range []string{`{}`, `{"step":"reboot"}`, `{"step":" remove_check"}`} {
		wantSlurmAnswer(t, post("missing", "remove", body), "a missing entry with "+body, http.StatusBadRequest, slurmRefusal("step", step))
	}
	wantSlurmAnswer(t, post("missing", "apply", checkBody), "a missing entry", http.StatusNotFound, lifecycleMissing)
	wantSlurmAnswer(t, post("missing", "remove", removeBody), "a missing entry", http.StatusNotFound, lifecycleMissing)

	uuid, _, _ := createSlurm(t, rig, slurmCreateBody)
	wantSlurmAnswer(t, post(uuid, "apply", applyBody), "an entry without a source", http.StatusConflict, slurmNotApplicable("no_source"))
	wantSlurmAnswer(t, post(uuid, "remove", removeBody), "an entry without a source", http.StatusConflict, slurmNotApplicable("no_source"))
	if err := rig.st.RevokeSlurmCluster(uuid); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{applyBody, checkBody} {
		wantSlurmAnswer(t, post(uuid, "apply", body), "a revoked entry without a source", http.StatusConflict, slurmNotApplicable("revoked"))
	}
	wantSlurmAnswer(t, post(uuid, "remove", removeBody), "a revoked entry without a source", http.StatusConflict, slurmNotApplicable("no_source"))

	unreadable := true
	failReads(t, rig.st, "slurm_clusters", &unreadable)
	wantSlurmAnswer(t, post(uuid, "apply", applyBody), "an unreadable entry", http.StatusInternalServerError, slurmEntryUnreadable)
	wantSlurmAnswer(t, post(uuid, "remove", removeBody), "an unreadable entry", http.StatusInternalServerError, slurmEntryUnreadable)
}

// A server without a provider service refuses an entry made from a cloud
// account, and the entry says the same, even once it is revoked.
func TestSlurmOperationsWithoutAProviderService(t *testing.T) {
	rig := newTokenRig(t)
	acct := &store.Provider{Name: "ali", Kind: "aliyun"}
	if err := rig.st.DB().Create(acct).Error; err != nil {
		t.Fatal(err)
	}
	entry, err := rig.st.CreateSlurmCluster(store.SlurmCluster{Name: "hpc", ServerURL: "https://gw.example:8800", RunAs: "root", InstallDir: "/a", ScriptDir: "/b",
		IdleReturnSeconds: 60, PendingTimeoutSeconds: 600, ProviderID: &acct.ID, ProviderClusterID: "ehpc-1"})
	if err != nil {
		t.Fatal(err)
	}
	for operation, body := range map[string]string{"apply": applyBody, "remove": removeBody} {
		wantSlurmAnswer(t, rig.do(rig.session, http.MethodPost, slurmEntriesPath+"/"+entry.UUID+"/"+operation, body), operation, http.StatusConflict, slurmNotApplicable("no_provider"))
	}
	source := map[string]any{"provider_id": float64(acct.ID), "provider_name": "ali", "provider_kind": "aliyun", "provider_cluster_id": "ehpc-1"}
	for _, revoked := range []bool{false, true} {
		if revoked {
			if err := rig.st.RevokeSlurmCluster(entry.UUID); err != nil {
				t.Fatal(err)
			}
		}
		item := slurmEntryItem(t, rig)
		if item["can_apply"] != false || item["can_remove"] != false || item["operation_blocked"] != "no_provider" || !reflect.DeepEqual(item["source"], source) {
			t.Fatalf("revoked %v: can_apply %v, can_remove %v, blocked %v, source %v", revoked, item["can_apply"], item["can_remove"], item["operation_blocked"], item["source"])
		}
	}
}

// The command is bounded by its own time and the time around it, and ends
// with the request: a client that leaves cancels it. A canceled command
// leaves what a failed one does: nothing seen of the entry, no log line and
// a dead one-time URL.
func TestACanceledSlurmCommandLeavesNothing(t *testing.T) {
	rig := newCommandRig(t)
	uuid, _ := rig.create("ehpc-sz-1")
	for operation, body := range map[string]string{"apply": applyBody, "remove": removeBody} {
		ctx, leave := context.WithCancel(context.Background())
		defer leave()
		var ended error
		var left time.Duration
		rig.drv.command = func(command context.Context, _ string) (provider.SlurmManagerRun, error) {
			if deadline, ok := command.Deadline(); ok {
				left = time.Until(deadline)
			}
			leave()
			select {
			case <-command.Done():
				ended = command.Err()
			case <-time.After(10 * time.Second):
				ended = errors.New("the command outlived the request")
			}
			return provider.SlurmManagerRun{}, ended
		}
		req := httptest.NewRequest(http.MethodPost, slurmEntriesPath+"/"+uuid+"/"+operation, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+rig.session)
		rec := httptest.NewRecorder()
		rig.h.ServeHTTP(rec, req)
		if !errors.Is(ended, context.Canceled) || rec.Body.Len() != 0 {
			t.Fatalf("%s: the command ended with %v; answered %s", operation, ended, rec.Body)
		}
		if left <= provider.SlurmApplyTimeout+60*time.Second || left > provider.SlurmApplyTimeout+90*time.Second {
			t.Fatalf("%s: the command had %v", operation, left)
		}
		rig.wantCodeDead("a canceled " + operation)
	}
	if got := waitingOf(t, rig.tokenRig, "ehpc-ehpc-sz-1"); !reflect.DeepEqual(got, map[string]any{"reason": "not_applied"}) {
		t.Fatalf("after canceled commands, waiting = %v", got)
	}
	if log := rig.log.String(); strings.Contains(log, "slurm cluster applied") || strings.Contains(log, "slurm cluster removal step") {
		t.Fatalf("logged %s", log)
	}
}

// What a run teaches the entry: a check what it found of the server's
// address and not that the setup ran, an apply both. A command that failed
// and a removal teach nothing, so an earlier finding stays.
func TestWhatASlurmCommandTeachesTheEntry(t *testing.T) {
	rig := newCommandRig(t)
	uuid, _ := rig.create("ehpc-sz-1")
	wantWaiting := func(after string, want map[string]any) {
		t.Helper()
		if got := waitingOf(t, rig.tokenRig, "ehpc-ehpc-sz-1"); !reflect.DeepEqual(got, want) {
			t.Fatalf("after %s, waiting = %v, want %v", after, got, want)
		}
	}
	run := func(what, operation, body string, status int) {
		t.Helper()
		if rec := rig.operate(uuid, operation, body); rec.Code != status {
			t.Fatalf("%s = %d %s", what, rec.Code, rec.Body)
		}
		rig.wantCodeDead(what)
	}
	unreached := map[string]any{"reason": "server_unreachable", "hosts": []any{map[string]any{"role": "controller", "name": "ctl", "status": "failed", "reason": "timeout"}}}

	rig.prints(checkOutput)
	run("a check", "apply", checkBody, http.StatusOK)
	wantWaiting("a check", map[string]any{"reason": "not_applied"})
	rig.prints(checkOutput + unreachedServer)
	run("a check that found the server unreachable", "apply", checkBody, http.StatusOK)
	wantWaiting("a check that found the server unreachable", unreached)

	rig.drv.command = func(context.Context, string) (provider.SlurmManagerRun, error) {
		return provider.SlurmManagerRun{}, &provider.SlurmApplyFailedError{Step: "assistant", Output: "not online"}
	}
	run("a failed apply", "apply", applyBody, statusProviderFailed)
	run("a failed removal", "remove", removeBody, statusProviderFailed)
	rig.prints("sh: 1: scontrol: not found\n")
	run("an apply that printed nothing it should", "apply", applyBody, statusProviderFailed)
	rig.prints(uninstallOutput)
	run("a removal", "remove", `{"step":"uninstall_agents"}`, http.StatusOK)
	wantWaiting("failed commands and a removal", unreached)

	rig.prints(setupDoneOutput)
	run("an apply", "apply", applyBody, http.StatusOK)
	wantWaiting("an apply", map[string]any{"reason": "joining"})
}

// A run that finished is remembered and its code dropped even when the entry
// then cannot be read for the answer; it is not logged.
func TestASlurmCommandWhoseEntryCannotBeShown(t *testing.T) {
	rig := newCommandRig(t)
	uuid, _ := rig.create("ehpc-sz-1")
	unreadable := false
	failReads(t, rig.st, "nodes", &unreadable)
	for _, tc := range []struct{ operation, body, output, waiting string }{
		{"remove", removeBody, removeNoopOutput, "not_applied"},
		{"apply", checkBody, checkOutput, "not_applied"},
		{"apply", applyBody, setupDoneOutput, "joining"},
	} {
		rig.drv.command = func(context.Context, string) (provider.SlurmManagerRun, error) {
			unreadable = true
			return provider.SlurmManagerRun{ManagerInstance: "i-mgr", Output: tc.output}, nil
		}
		what := tc.operation + " " + tc.body
		wantSlurmAnswer(t, rig.operate(uuid, tc.operation, tc.body), what, http.StatusInternalServerError, slurmEntryUnreadable)
		unreadable = false
		rig.wantCodeDead(what)
		if got := waitingOf(t, rig.tokenRig, "ehpc-ehpc-sz-1"); got["reason"] != tc.waiting {
			t.Fatalf("after %s, waiting = %v, want %s", what, got, tc.waiting)
		}
	}
	if log := rig.log.String(); strings.Contains(log, "slurm cluster applied") || strings.Contains(log, "slurm cluster removal step") {
		t.Fatalf("logged %s", log)
	}
}

// An apply and each removal step are logged with how they came out, a check
// is not; removing what is not there is a noop and not a failure.
func TestSlurmCommandsAreLogged(t *testing.T) {
	rig := newCommandRig(t)
	uuid, _ := rig.create("ehpc-sz-1")
	rig.prints(checkOutput)
	if rec := rig.operate(uuid, "apply", checkBody); rec.Code != http.StatusOK || strings.Contains(rig.log.String(), "slurm cluster applied") {
		t.Fatalf("check = %d, logged %s", rec.Code, rig.log)
	}
	rig.prints("GWKS_APPLY gres=added node=gpu000\n" + setupDoneOutput + "GWKS_APPLY resume=failed node=gpu000\n")
	if rec := rig.operate(uuid, "apply", applyBody); rec.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", rec.Code, rec.Body)
	}
	rig.prints(uninstallOutput)
	if rec := rig.operate(uuid, "remove", `{"step":"uninstall_agents"}`); rec.Code != http.StatusOK {
		t.Fatalf("uninstall_agents = %d %s", rec.Code, rec.Body)
	}
	rig.prints(removeNoopOutput)
	rec := rig.operate(uuid, "remove", removeBody)
	got := decodeMap(t, rec.Body.Bytes())
	delete(got, "cluster")
	if want := map[string]any{"step": "remove_check", "status": "noop", "manager_instance": "i-mgr", "wait_seconds": float64(0)}; rec.Code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("remove_check = %d %v", rec.Code, got)
	}
	log := rig.log.String()
	for _, line := range []string{
		`msg="slurm cluster applied" cluster=ehpc-ehpc-sz-1 manager=i-mgr status=partial gres_added=1 resumed=0`,
		`msg="slurm cluster removal step" cluster=ehpc-ehpc-sz-1 step=uninstall_agents manager=i-mgr status=ok`,
		`msg="slurm cluster removal step" cluster=ehpc-ehpc-sz-1 step=remove_check manager=i-mgr status=noop`,
	} {
		if strings.Count(log, line) != 1 {
			t.Fatalf("the log lacks %s:\n%s", line, log)
		}
	}
}

// answerNthAccountRead makes the *nth read of the cloud accounts from when it
// is set answer err; zero leaves them alone.
func answerNthAccountRead(t *testing.T, st *store.Store, nth *int, err *error) {
	t.Helper()
	const name = "test:slurm_account_read"
	if regErr := st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if *nth == 0 || tx.Statement.Table != "providers" {
			return
		}
		if *nth--; *nth == 0 {
			_ = tx.AddError(*err)
		}
	}); regErr != nil {
		t.Fatal(regErr)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
}

// The cloud account is read to place the cluster and again to run the
// command. One that is gone either time is a refusal, one that cannot be
// read a server failure; no command is sent.
func TestSlurmOperationsOnAnAccountThatIsGoneOrUnreadable(t *testing.T) {
	rig := newCommandRig(t)
	rig.prints(setupDoneOutput)
	uuid, _ := rig.create("ehpc-sz-1")
	nth, answer := 0, error(nil)
	answerNthAccountRead(t, rig.st, &nth, &answer)
	for operation, body := range map[string]string{"apply": applyBody, "remove": removeBody} {
		for _, tc := range []struct {
			read   int
			err    error
			status int
			body   string
		}{
			{1, gorm.ErrRecordNotFound, http.StatusConflict, slurmNotApplicable("no_provider")},
			{1, errors.New("injected read failure"), http.StatusInternalServerError, slurmEntryUnreadable},
			{2, gorm.ErrRecordNotFound, http.StatusConflict, `{"code":"SLURM_APPLY_NOT_APPLICABLE","error":"not found","params":{"reason":"no_provider"}}`},
			{2, errors.New("injected read failure"), http.StatusInternalServerError, slurmEntryUnreadable},
		} {
			nth, answer = tc.read, tc.err
			wantSlurmAnswer(t, rig.operate(uuid, operation, body), operation+" with "+tc.err.Error(), tc.status, tc.body)
			if nth != 0 {
				t.Fatalf("%s: the account was not read %d times", operation, tc.read)
			}
		}
	}
	if len(rig.drv.runs) != 0 {
		t.Fatalf("%d commands reached the manager node", len(rig.drv.runs))
	}
}

// The entries' list answers whatever it can read of the cloud accounts: an
// account that cannot be read names no reason, as one whose instances cannot.
func TestSlurmEntriesOfAnUnreadableAccount(t *testing.T) {
	rig := newApplyRig(t, okRun(""))
	rig.create("ehpc-sz-1")
	for table, name := range map[string]string{"providers": "", "provider_instances": "ali"} {
		unreadable := true
		failReads(t, rig.st, table, &unreadable)
		item := slurmEntryItem(t, rig.tokenRig)
		unreadable = false
		kind := ""
		if name != "" {
			kind = rig.applyKind()
		}
		source := map[string]any{"provider_id": float64(rig.providerID), "provider_name": name, "provider_kind": kind, "provider_cluster_id": "ehpc-sz-1"}
		if _, blocked := item["operation_blocked"]; blocked || item["can_apply"] != false || item["can_remove"] != false || !reflect.DeepEqual(item["source"], source) {
			t.Fatalf("%s unreadable: can_apply %v, can_remove %v, blocked %v, source %v", table, item["can_apply"], item["can_remove"], item["operation_blocked"], item["source"])
		}
	}
}

func (r *applyRig) applyKind() string { return r.drv.Name() }

// However many entries an account has, a listing reads the account, its
// instances and the cloud's listing of it as often as for one entry.
func TestSlurmEntriesReadTheirAccountOnce(t *testing.T) {
	rig, drv := newHPCListRig(t)
	var accounts, instances atomic.Int32
	const name = "test:slurm_account_reads"
	if err := rig.st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		switch tx.Statement.Table {
		case "providers":
			accounts.Add(1)
		case "provider_instances":
			instances.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rig.st.DB().Callback().Query().Remove(name) })
	list := func(entries int) (int32, int32) {
		t.Helper()
		accounts.Store(0)
		instances.Store(0)
		rec := rig.do(rig.session, http.MethodGet, slurmEntriesPath, "")
		if rec.Code != http.StatusOK || decodeMap(t, rec.Body.Bytes())["total"] != float64(entries) {
			t.Fatalf("entries = %d %s", rec.Code, rec.Body)
		}
		return accounts.Load(), instances.Load()
	}
	rig.create("ehpc-sz-9")
	oneAccounts, oneInstances := list(1)
	for _, cluster := range []string{"ehpc-sz-1", "ehpc-sz-2", "ehpc-gone"} {
		rig.create(cluster)
	}
	if a, i := list(4); a != oneAccounts || i != oneInstances || oneInstances != 1 {
		t.Fatalf("four entries read accounts %d and instances %d times, one entry %d and %d", a, i, oneAccounts, oneInstances)
	}
	if n := drv.lists.Load(); n != 1 {
		t.Fatalf("the cloud was read %d times", n)
	}
}
