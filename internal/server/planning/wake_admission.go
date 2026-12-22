// wake_admission.go is the ledger as a wake weighs it: whether the sleepers a
// wake names fit back on their cards, who keeps the memory they lack, and the
// claims they take back when they wake.

package planning

import (
	"slices"

	"gpuworks.ai/gpuworks/internal/server/sleep"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// WakeVerdict is the sleep policy's answer to a wake, as WakeAdmission
// hands it to callers that reach the policy through planning.
type WakeVerdict = sleep.Verdict

// What keeps the memory a refused wake lacks (sleep.HeldBy), for callers that
// reach the policy through planning.
const (
	WakeHeldByOccupants = sleep.HeldByOccupants
	WakeHeldBySleepers  = sleep.HeldBySleepers
	WakeHeldByUnknown   = sleep.HeldByUnknown
)

// WakeHeldBy is sleep.HeldBy.
func WakeHeldBy(occupants, sleepers int) string { return sleep.HeldBy(occupants, sleepers) }

// WakeCanYield is sleep.CanYield.
func WakeCanYield(heldBy string) bool { return sleep.CanYield(heldBy) }

// NeedsRoomToWake reports whether waking an instance needs its GPU memory
// back: exactly the sleepers the ledger charges residue for (chargesResidue).
// Any other instance is charged its full claim already - one only ordered to
// sleep, one whose wake is in flight, one whose sleep failed and was rolled
// back - so waking it takes nothing more, and counting its claim again would
// refuse the wake against the instance's own memory.
func NeedsRoomToWake(st DeploymentInstancesReader, in *store.Instance) bool {
	return chargesResidue(st, in)
}

// claimsFor is the GPU memory the sleepers on a node take back when they
// wake (wakeClaims of each).
func claimsFor(st GPUAllocationsReader, node *store.Node, insts []store.Instance) []sleep.Claim {
	var claims []sleep.Claim
	residue := newResidues(st)
	for i := range insts {
		claims = append(claims, wakeClaims(st, node, &insts[i], residue)...)
	}
	return claims
}

// WakeRefusal is sleepers a wake leaves asleep: a replica's instances on the
// node whose GPUs cannot take them back, with that node's verdict.
type WakeRefusal struct {
	Node      *store.Node
	Instances []store.Instance
	Verdict   WakeVerdict
}

// AdmitWake checks a wake of the named sleepers, the awake claims, sleepers'
// residue and awake occupants of each node weighed by the sleep policy. All
// at once (partial false), each node admits its sleepers together or refuses
// them together. A partial wake admits, in order, each replica (a group: a
// multi-node replica's leader and followers wake together, on their own
// nodes) whose every member still fits once the replicas admitted before it
// are back, and refuses the rest whole. Each node's ledger is read once.
//
// The sleepers are one deployment's, so a refusal names only the deployments
// of its tenant and counts those of other tenants (ADR 0099 decision 7):
// cards are shared by every tenant, their names are not.
func AdmitWake(st WakeAdmissionReader, groups [][]store.Instance, partial bool) ([]store.Instance, []WakeRefusal, error) {
	tenant := wakingTenant(groups)
	nodes := map[uint]*store.Node{}
	states := map[uint][]sleep.GPUState{}
	var order []uint
	nodeOf := func(id uint) (*store.Node, error) {
		if node := nodes[id]; node != nil {
			return node, nil
		}
		node, err := st.NodeByID(id)
		if err != nil {
			return nil, err
		}
		nodes[id], states[id] = node, wakeStates(st, node, tenant)
		order = append(order, id)
		return node, nil
	}
	if !partial {
		byNode := map[uint][]store.Instance{}
		var all []store.Instance
		for _, group := range groups {
			for _, in := range group {
				if _, err := nodeOf(in.NodeID); err != nil {
					return nil, nil, err
				}
				byNode[in.NodeID] = append(byNode[in.NodeID], in)
				all = append(all, in)
			}
		}
		var refused []WakeRefusal
		for _, id := range order {
			if verdict := sleep.AdmitWake(states[id], claimsFor(st, nodes[id], byNode[id])); !verdict.OK() {
				nameSleepers(st, &verdict, tenant)
				refused = append(refused, WakeRefusal{Node: nodes[id], Instances: byNode[id], Verdict: verdict})
			}
		}
		if len(refused) > 0 {
			return nil, refused, nil
		}
		return all, nil, nil
	}
	admittedClaims := map[uint][]sleep.Claim{}
	var admitted []store.Instance
	var refused []WakeRefusal
	for _, group := range groups {
		own := map[uint][]sleep.Claim{}
		var groupOrder []uint
		for i := range group {
			if _, err := nodeOf(group[i].NodeID); err != nil {
				return nil, nil, err
			}
			if _, seen := own[group[i].NodeID]; !seen {
				groupOrder = append(groupOrder, group[i].NodeID)
			}
			own[group[i].NodeID] = append(own[group[i].NodeID], claimsFor(st, nodes[group[i].NodeID], group[i:i+1])...)
		}
		fits := true
		for _, id := range groupOrder {
			claims := append(append([]sleep.Claim{}, admittedClaims[id]...), own[id]...)
			if verdict := sleep.AdmitWake(states[id], claims); !verdict.OK() {
				nameSleepers(st, &verdict, tenant)
				refused = append(refused, WakeRefusal{Node: nodes[id], Instances: group, Verdict: verdict})
				fits = false
				break
			}
		}
		if !fits {
			continue
		}
		for id, claims := range own {
			admittedClaims[id] = append(admittedClaims[id], claims...)
		}
		admitted = append(admitted, group...)
	}
	return admitted, refused, nil
}

// wakingTenant is the tenant of the sleepers a wake names, all of one
// deployment; the default tenant when it names none.
func wakingTenant(groups [][]store.Instance) store.TenantID {
	for _, group := range groups {
		for _, in := range group {
			if in.TenantID != 0 {
				return in.TenantID
			}
		}
	}
	return store.DefaultTenantID
}

// wakeStates is the node's GPUs as the sleep policy weighs a wake: awake
// claims, sleepers' residue, who is awake on each and who sleeps there. The
// awake deployments of tenants other than tenant are kept by id, unnamed; an
// instance row carries its tenant, so this reads nothing more.
func wakeStates(st GPUAllocationsReader, node *store.Node, tenant store.TenantID) []sleep.GPUState {
	allocations := GPUAllocations(st, node)
	var states []sleep.GPUState
	for _, g := range node.OwnedGPUs() {
		a := allocations[g.Index]
		state := sleep.GPUState{Index: g.Index, MemoryTotal: g.MemoryTotal, AwakeBytes: a.AllocatedBytes, SleepingBytes: a.SleepingBytes, HeldOutside: g.HeldOutsidePlatform()}
		for i := range a.Instances {
			if chargesResidue(st, &a.Instances[i]) {
				state.Sleepers = append(state.Sleepers, sleep.Sleeper{Instance: a.Instances[i].UUID, DeploymentID: a.Instances[i].DeploymentID})
				continue
			}
			if !SameTenant(a.Instances[i].TenantID, tenant) {
				if !slices.Contains(state.OtherTenantOccupants, a.Instances[i].DeploymentID) {
					state.OtherTenantOccupants = append(state.OtherTenantOccupants, a.Instances[i].DeploymentID)
				}
				continue
			}
			name := a.Instances[i].UUID
			if dep, err := st.GetDeployment(a.Instances[i].DeploymentID); err == nil {
				name = dep.Name
			}
			state.Occupants = append(state.Occupants, name)
		}
		states = append(states, state)
	}
	return states
}

// deploymentReader reads one deployment row.
type deploymentReader interface {
	GetDeployment(id uint) (*store.Deployment, error)
}

// nameSleepers fills in the names of the sleeping deployments a refusal says
// keep memory on its cards, read only once a wake is refused. A deployment
// gone since is left unnamed; one of another tenant than tenant is counted in
// OtherTenantSleepers instead (ADR 0099 decision 7).
func nameSleepers(st deploymentReader, verdict *sleep.Verdict, tenant store.TenantID) {
	type sleeper struct {
		name  string
		other bool
	}
	seen := map[uint]sleeper{}
	for i := range verdict.Shortfalls {
		s := &verdict.Shortfalls[i]
		for _, id := range s.SleeperDeployments {
			known, ok := seen[id]
			if !ok {
				if dep, err := st.GetDeployment(id); err == nil {
					known = sleeper{name: dep.Name, other: !SameTenant(dep.TenantID, tenant)}
				}
				seen[id] = known
			}
			name := known.name
			if known.other {
				s.OtherTenantSleepers = append(s.OtherTenantSleepers, id)
				continue
			}
			if name != "" {
				s.Sleepers = append(s.Sleepers, name)
			}
		}
	}
}

// wakeClaims is the GPU memory a sleeper takes back when it wakes; none for
// an instance that does not need room (NeedsRoomToWake).
func wakeClaims(st GPUAllocationsReader, node *store.Node, in *store.Instance, residue *residues) []sleep.Claim {
	if !NeedsRoomToWake(st, in) {
		return nil
	}
	_, _, archFamily, _ := nodeGPUProfile(node)
	capacity := map[int]int64{}
	for _, g := range node.OwnedGPUs() {
		capacity[g.Index] = g.MemoryTotal
	}
	claim := instanceClaim(st, in, archFamily)
	var claims []sleep.Claim
	for _, gi := range parseInts(in.GPUIndexes) {
		bytes := claim
		if bytes <= 0 {
			// A whole-GPU engine reclaims its utilization share of the card.
			bytes = int64(float64(capacity[gi]) * instanceGPUMemUtil(st, in, ledgerFactsOf(in).Engine))
		}
		claims = append(claims, sleep.Claim{GPUIndex: gi, Instance: in.UUID, Bytes: bytes, ResidueBytes: residue.of(in)})
	}
	return claims
}
