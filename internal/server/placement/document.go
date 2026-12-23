package placement

// Document is a deployment's placement as a deploy request states it and as
// the deployment row stores it (store.Deployment.Placement): the cards it
// pins, its parallel degrees, and the shape of a PD or multi-node
// deployment's replicas. Where a deployment may run is not here: that is its
// node requirements.
//
// A request is decoded into it strictly, so a key it does not declare or a
// value of the wrong JSON type is refused with its path (placement.nnodes,
// placement.tp). A stored row is read leniently (planning.ParsePlacement of
// the column text), so a row an older server wrote keeps reading as it did.
type Document struct {
	// GPUs are the cards an operator chose, on each node of the deployment
	// (on every rank of a multi-node one). They consent to sharing those
	// cards with processes outside the platform (ADR 0068).
	GPUs []int `json:"gpus,omitempty"`
	// GPUIndexes is the older spelling a client echoes back from a confirmed
	// plan. It pins the same cards but is not the operator's choice; GPUs
	// wins when both are set.
	GPUIndexes []int `json:"gpu_indexes,omitempty"`
	// TP and PP are the tensor and pipeline parallel degrees over the whole
	// deployment (package parallelism); nil is unstated. A stated degree is
	// at least one.
	TP *int `json:"tp,omitempty"`
	PP *int `json:"pp,omitempty"`
	// PD is set on a PD disaggregated deployment (ADR 0028): its roles, each
	// with its own degrees and one unit per instance. GPUs, TP and PP above
	// do not apply to it.
	PD *PD `json:"pd,omitempty"`
	// Units lists an ordinary multi-node deployment's replicas: each one's
	// leader node and follower nodes, in rank order.
	Units []Unit `json:"units,omitempty"`
}

// PD is a PD deployment's roles: which mode, and for each role its degrees
// and one unit per instance.
type PD struct {
	Mode  string          `json:"mode"`
	Roles map[string]Role `json:"roles"`
	// KVLoadFailure is the decode engine's policy when pulling KV fails
	// (pdmode.KVLoad*); empty is the default.
	KVLoadFailure string `json:"kv_load_failure,omitempty"`
	// Fallback is the gateway's behaviour when no prefill instance can take
	// a request (pdmode.Fallback*); empty is the default.
	Fallback string `json:"fallback,omitempty"`
}

// Role is one PD role's shape. TP and PP are degrees over one instance;
// every unit of the role runs them.
type Role struct {
	TP    int    `json:"tp,omitempty"`
	PP    int    `json:"pp,omitempty"`
	Units []Unit `json:"units"`
}

// Unit is one instance: the node its leader runs on and, optionally, the
// GPUs it is pinned to. Without GPUs the scheduler picks the rank's share on
// the node. Followers make the instance a multi-node group: each is one more
// headless rank on its own node, in rank order. The leader is what the
// gateway and the other role talk to.
type Unit struct {
	NodeUUID         string `json:"node_uuid"`
	GPUIndexes       []int  `json:"gpus,omitempty"`
	EchoedGPUIndexes []int  `json:"gpu_indexes,omitempty"`
	Followers        []Rank `json:"followers,omitempty"`
}

// Rank is one follower rank of a multi-node unit.
type Rank struct {
	NodeUUID         string `json:"node_uuid"`
	GPUIndexes       []int  `json:"gpus,omitempty"`
	EchoedGPUIndexes []int  `json:"gpu_indexes,omitempty"`
}

// ReplicaPins returns the cards an ordinary replica rank is pinned to.
// Usable cards chosen by the operator take precedence over an echoed
// plan. The second result records whether the pins were chosen directly.
func (r Rank) ReplicaPins() (indexes []int, operatorChose bool) {
	if cards := StoredCardIndexes(r.GPUIndexes); len(cards) > 0 {
		return cards, true
	}
	return StoredCardIndexes(r.EchoedGPUIndexes), false
}

// StoredCardIndexes copies a stored card list, keeping the first valid
// occurrence of each index. A missing list stays nil.
func StoredCardIndexes(indexes []int) []int {
	if indexes == nil {
		return nil
	}
	cards := make([]int, 0, len(indexes))
	seen := make(map[int]bool, len(indexes))
	for _, index := range indexes {
		if index >= 0 && !seen[index] {
			seen[index] = true
			cards = append(cards, index)
		}
	}
	return cards
}

// Ranks is the unit's ranks in rank order: the leader (rank 0) and then its
// followers. A single-node unit has one.
func (u Unit) Ranks() []Rank {
	out := make([]Rank, 0, 1+len(u.Followers))
	out = append(out, Rank{NodeUUID: u.NodeUUID, GPUIndexes: u.GPUIndexes, EchoedGPUIndexes: u.EchoedGPUIndexes})
	return append(out, u.Followers...)
}

// MultiNode reports whether the unit spans nodes.
func (u Unit) MultiNode() bool { return len(u.Followers) > 0 }

// Pinned is the cards the document pins on each node: GPUs, or the echoed
// plan's GPUIndexes when it names none.
func (d *Document) Pinned() []int {
	if d == nil {
		return nil
	}
	if d.GPUs != nil {
		return d.GPUs
	}
	return d.GPUIndexes
}

// Degree is a stated degree's value, 0 when unstated.
func Degree(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

// Clone is a deep copy, so a caller that normalizes a request's placement
// does not write into the request it was given.
func (d *Document) Clone() *Document {
	if d == nil {
		return nil
	}
	out := *d
	out.GPUs = cloneInts(d.GPUs)
	out.GPUIndexes = cloneInts(d.GPUIndexes)
	if d.TP != nil {
		tp := *d.TP
		out.TP = &tp
	}
	if d.PP != nil {
		pp := *d.PP
		out.PP = &pp
	}
	out.PD = d.PD.Clone()
	out.Units = cloneUnits(d.Units)
	return &out
}

// Clone is a deep copy of a PD section.
func (p *PD) Clone() *PD {
	if p == nil {
		return nil
	}
	out := *p
	if p.Roles != nil {
		out.Roles = make(map[string]Role, len(p.Roles))
		for name, role := range p.Roles {
			role.Units = cloneUnits(role.Units)
			out.Roles[name] = role
		}
	}
	return &out
}

func cloneUnits(units []Unit) []Unit {
	if units == nil {
		return nil
	}
	out := make([]Unit, len(units))
	for i, unit := range units {
		unit.GPUIndexes = cloneInts(unit.GPUIndexes)
		unit.EchoedGPUIndexes = cloneInts(unit.EchoedGPUIndexes)
		if unit.Followers != nil {
			followers := make([]Rank, len(unit.Followers))
			for j, rank := range unit.Followers {
				rank.GPUIndexes = cloneInts(rank.GPUIndexes)
				rank.EchoedGPUIndexes = cloneInts(rank.EchoedGPUIndexes)
				followers[j] = rank
			}
			unit.Followers = followers
		}
		out[i] = unit
	}
	return out
}

func cloneInts(values []int) []int {
	if values == nil {
		return nil
	}
	return append([]int(nil), values...)
}

// MinDegree is the smallest parallel degree a placement states.
const MinDegree = 1

// DegreeSpec is one parallel degree a placement states, as the deploy form's
// dictionary describes it (deploy.Profile.PlacementDegrees): its key in the
// placement, the JSON type it takes and its least value, so a client renders
// the input from it and does not restate the rule.
type DegreeSpec struct {
	Key  string `json:"key"`
	Type string `json:"type"`
	Min  int    `json:"min"`
	Step int    `json:"step"`
}

// DegreeSpecs are the degrees a placement states: tensor and pipeline
// parallel, whole numbers of at least MinDegree. A PD role states the same
// two for its own instances.
func DegreeSpecs() []DegreeSpec {
	return []DegreeSpec{
		{Key: "tp", Type: "integer", Min: MinDegree, Step: 1},
		{Key: "pp", Type: "integer", Min: MinDegree, Step: 1},
	}
}
