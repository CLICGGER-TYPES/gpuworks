package benchexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchqueue"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// admit runs one admission round (ADR 0124 decision 4) and reports whether
// it admitted a server-origin run, which this term then claims. With nothing
// queued the round is one count over the state index.
func (e *Executor) admit(t *term) bool {
	if t.ctx.Err() != nil {
		return false
	}
	if n, err := e.d.Store.CountQueuedBenchmarkRuns(); err != nil || n == 0 {
		return false
	}
	open, err := e.d.Store.ActiveBenchmarkRuns()
	if err != nil {
		e.d.Log.Warn("benchmark admission: read open runs", "err", err)
		return false
	}
	runs := make([]benchqueue.Run, len(open))
	for i, run := range open {
		runs[i] = run.QueueRun()
	}
	policy := e.d.Store.BenchmarkQueuePolicy()
	round := store.BenchmarkAdmissionRound{Now: time.Now().UTC(), MaxWait: policy.MaxWait()}
	for _, id := range benchqueue.Evaluate(runs).Admissible(runs) {
		run, err := e.d.Store.GetBenchmarkRun(id)
		if err != nil || run.State != "queued" || !run.CreatedAt.After(round.Now.Add(-round.MaxWait)) {
			// Gone, admitted meanwhile, or ending at the wait limit in
			// this same round.
			continue
		}
		// A disabled tenant starts no run (ADR 0100 decision 5): one queued
		// before the disable ends here, whatever it measures and whatever
		// credential it carries. A state that cannot be read leaves it
		// queued for the next round.
		switch err := e.d.Store.TenantRefusal(run.TenantID); {
		case errors.Is(err, store.ErrTenantDisabled):
			round.CredentialExpired = append(round.CredentialExpired, store.BenchmarkCredentialExpired{RunID: id, Reason: CredentialTenantDisabled})
			continue
		case err != nil:
			e.d.Log.Warn("benchmark admission: read the tenant state", "run", id, "err", err)
			continue
		}
		admission, gone, err := e.recheck(run)
		if err != nil {
			e.d.Log.Warn("benchmark admission: recheck target", "run", id, "err", err)
			continue
		}
		if gone != nil {
			round.Gone = append(round.Gone, *gone)
			continue
		}
		var refused *CredentialRefused
		switch err := e.checkCredential(run); {
		case errors.As(err, &refused):
			round.CredentialExpired = append(round.CredentialExpired, store.BenchmarkCredentialExpired{RunID: id, Reason: refused.Reason})
		case err != nil:
			// Not a verdict: the run stays queued and is checked again.
			e.d.Log.Warn("benchmark admission: check gateway credential", "run", id, "err", err)
		default:
			round.Admit = append(round.Admit, admission)
		}
	}
	out, err := t.writes.Admit(round)
	if err != nil {
		if t.ctx.Err() == nil {
			e.d.Log.Warn("benchmark admission round", "err", err)
		}
		return false
	}
	server := false
	for _, run := range out.Admitted {
		if run.LoadOrigin == "server" {
			server = true
			continue
		}
		if e.d.NodeSync != nil {
			_ = e.d.NodeSync.SyncNode(run.LoadOrigin)
		}
	}
	return server
}

// recheck looks at a candidate's target again (ADR 0124 decision 5): what
// was deleted while it waited ends it, and what it will measure is
// snapshotted anew, with a warning when that differs from what it was
// created against. A load origin node that is only offline is not gone.
func (e *Executor) recheck(run *store.BenchmarkRun) (store.BenchmarkAdmission, *store.BenchmarkTargetGone, error) {
	admission := store.BenchmarkAdmission{RunID: run.ID}
	if run.LoadOrigin != "server" {
		if _, err := e.d.Store.NodeByUUID(run.LoadOrigin); errors.Is(err, store.ErrNotFound) {
			return admission, &store.BenchmarkTargetGone{RunID: run.ID, What: "node", ID: run.LoadOrigin}, nil
		} else if err != nil {
			return admission, nil, err
		}
	}
	var created Snapshot
	createdKnown := run.TargetSnapshot != "" && json.Unmarshal([]byte(run.TargetSnapshot), &created) == nil
	in := SnapshotInput{TargetKind: run.TargetKind, Entry: entryOf(run, created), BaseURL: run.BaseURL, Model: run.Model, LoadOrigin: run.LoadOrigin, NumGPUs: run.NumGPUs}
	if run.TargetKind == "instance" && run.DeploymentID != 0 {
		dep, err := e.d.Store.GetDeployment(run.DeploymentID)
		if errors.Is(err, store.ErrNotFound) {
			return admission, &store.BenchmarkTargetGone{RunID: run.ID, What: "deployment", ID: fmt.Sprint(run.DeploymentID)}, nil
		} else if err != nil {
			return admission, nil, err
		}
		instances, err := e.d.Store.InstancesForDeployment(dep.ID)
		if err != nil {
			return admission, nil, err
		}
		leader := instanceNamed(instances, run.InstanceUUID)
		if leader == nil {
			if in.Entry == EntryInstance {
				// The run measures that one instance, directly.
				return admission, &store.BenchmarkTargetGone{RunID: run.ID, What: "instance", ID: run.InstanceUUID}, nil
			}
			// A gateway run names the leader only to describe the
			// deployment; it describes the one serving now.
			if leader = currentLeader(instances); leader != nil {
				admission.InstanceUUID = leader.UUID
			}
		}
		in.Deployment, in.Leader, in.Instances = dep, leader, instances
	}
	snapshot, err := TargetSnapshot(e.d.Store, in)
	if err != nil {
		return admission, nil, err
	}
	admission.TargetSnapshot = snapshot
	var now Snapshot
	if createdKnown && json.Unmarshal([]byte(snapshot), &now) == nil && changedWhileQueued(created, now) {
		admission.Warnings = []string{proto.BenchmarkWarningTargetChangedWhileQueued}
	}
	return admission, nil, nil
}

// checkCredential asks, for a run that loads through the gateway, whether
// the credential its create stored would still authenticate (ADR 0124,
// 2026-12-04 amendment): a queued run may wait longer than the sign-in it
// was created with lives. It answers as Deps.GatewayCredential does. Other
// runs carry the user's own endpoint key or no credential, and are not
// checked.
func (e *Executor) checkCredential(run *store.BenchmarkRun) error {
	if e.d.GatewayCredential == nil || run.TargetKind != "instance" || run.LoadOrigin != "server" {
		return nil
	}
	var created Snapshot
	if run.TargetSnapshot != "" {
		_ = json.Unmarshal([]byte(run.TargetSnapshot), &created)
	}
	if entryOf(run, created) != EntryGateway {
		return nil
	}
	bearer, err := store.DecryptAIKey(e.d.Secretbox, run.APIKey)
	if err != nil {
		return fmt.Errorf("read the stored gateway credential: %w", err)
	}
	return e.d.GatewayCredential(bearer)
}

// entryOf is the entry a run was created with; a snapshot from before
// entries were recorded is a gateway run from the server and a direct one
// from a node.
func entryOf(run *store.BenchmarkRun, created Snapshot) string {
	switch {
	case run.TargetKind != "instance":
		return ""
	case created.Entry != "":
		return created.Entry
	case run.LoadOrigin == "server":
		return EntryGateway
	}
	return EntryInstance
}

func instanceNamed(instances []store.Instance, uuid string) *store.Instance {
	if uuid == "" {
		return nil
	}
	for i := range instances {
		if instances[i].UUID == uuid {
			return &instances[i]
		}
	}
	return nil
}

// currentLeader is the instance a gateway run of the deployment describes:
// an awake, running rank 0 that answers chat (not a prefill instance).
func currentLeader(instances []store.Instance) *store.Instance {
	for i := range instances {
		in := &instances[i]
		if in.State == proto.InstRunning && !planning.InstanceAsleep(in) && !in.Headless && in.APIPort > 0 &&
			in.NodeRank == 0 && (in.Role == "" || in.Role == pdmode.RoleDecode) {
			return in
		}
	}
	return nil
}

// changedWhileQueued says whether what a run measures differs from what it
// was created against: the image, the launch arguments and limits, or the
// set of cards serving it.
func changedWhileQueued(created, now Snapshot) bool {
	return created.Image != now.Image ||
		created.CommandMode != now.CommandMode ||
		!reflect.DeepEqual(created.Entrypoint, now.Entrypoint) ||
		!reflect.DeepEqual(created.Argv, now.Argv) ||
		!reflect.DeepEqual(created.Env, now.Env) ||
		!reflect.DeepEqual(created.DockerArgs, now.DockerArgs) ||
		!reflect.DeepEqual(created.ContainerLimits, now.ContainerLimits) ||
		!sameCards(created.GPUs, now.GPUs)
}

func sameCards(a, b []SnapshotGPU) bool {
	type card struct {
		node  uint
		index int
		uuid  string
	}
	count := map[card]int{}
	for _, g := range a {
		count[card{g.NodeID, g.Index, g.UUID}]++
	}
	for _, g := range b {
		count[card{g.NodeID, g.Index, g.UUID}]--
	}
	for _, n := range count {
		if n != 0 {
			return false
		}
	}
	return true
}
