package controller

import (
	"encoding/json"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// relModelPath is the node-relative directory for a model's weights.
func relModelPath(m *store.Model) string { return store.ModelArtifactPath(m) }

// pickPort allocates a host port in the engine port range not used by other
// instances on the node nor by the host listeners its agent reports. Engines
// run on the host network, so either would make the launch fail to bind. A
// node with no free port gets the rejection to record instead.
func (c *Controller) pickPort(node *store.Node) (int, *scheduler.Reason) {
	ports, rejected := c.pickPorts(node, 1)
	if rejected != nil {
		return 0, rejected
	}
	return ports[0], nil
}

// pickPorts allocates one block of consecutive host ports per requested size,
// each free as pickPort's port is and no two blocks overlapping, and returns
// the first port of each block. A PD instance takes its API port and its side
// channel block in one call; the caller writes every port into
// Instance.Ports so the next allocation on the node avoids them.
func (c *Controller) pickPorts(node *store.Node, sizes ...int) ([]int, *scheduler.Reason) {
	return c.pickAPIPorts(node, nil, sizes...)
}

// pickAPIPorts is pickPorts for an instance of dep, whose own command may
// state its API port (planning.RequestedAPIPort): then the first block is
// that port, refused with engine_port_taken where it is taken
// (network.RequestedPortTaken), and the other blocks come from the range
// around it. A nil dep, or one stating none, allocates them all.
func (c *Controller) pickAPIPorts(node *store.Node, dep *store.Deployment, sizes ...int) ([]int, *scheduler.Reason) {
	insts, _ := c.store.InstancesForNode(node.ID)
	inv := network.Inventory(*node)
	used := network.TakenEnginePorts(inv, insts)
	if want := planning.RequestedAPIPort(dep); want > 0 && len(sizes) > 0 {
		if network.RequestedPortTaken(inv, insts, want) {
			rejected := scheduler.EnginePortTaken(node.DisplayName(), want)
			return nil, &rejected
		}
		used[want] = true
		rest, rejected := c.allocatePorts(node, inv, used, sizes[1:]...)
		if rejected != nil {
			return nil, rejected
		}
		return append([]int{want}, rest...), nil
	}
	return c.allocatePorts(node, inv, used, sizes...)
}

// requestedPortRefusal is engine_port_taken when the API port dep's own
// command states is taken on node, nil when it states none or the port is
// free there.
func (c *Controller) requestedPortRefusal(dep *store.Deployment, node *store.Node) (*scheduler.Reason, error) {
	want := planning.RequestedAPIPort(dep)
	if want <= 0 {
		return nil, nil
	}
	insts, err := c.store.InstancesForNode(node.ID)
	if err != nil {
		return nil, err
	}
	if network.RequestedPortTaken(network.Inventory(*node), insts, want) {
		rejected := scheduler.EnginePortTaken(node.DisplayName(), want)
		return &rejected, nil
	}
	return nil, nil
}

// allocatePorts takes one block per size from the node's engine port range,
// skipping used.
func (c *Controller) allocatePorts(node *store.Node, inv *proto.NetInventory, used map[int]bool, sizes ...int) ([]int, *scheduler.Reason) {
	r := c.EnginePorts()
	if inv != nil {
		if own := inv.EnginePortRange; own != nil && own.Valid() {
			r = *own
		}
	}
	r = c.kubeEnginePorts(node, r)
	out := make([]int, len(sizes))
	next := r.Start
	for i, size := range sizes {
		size = max(size, 1)
		found := false
		for base := next; base+size-1 <= r.End; base++ {
			free := true
			for p := base; p < base+size; p++ {
				if used[p] {
					free = false
					base = p
					break
				}
			}
			if !free {
				continue
			}
			out[i], found = base, true
			for p := base; p < base+size; p++ {
				used[p] = true
			}
			next = base + size
			break
		}
		if !found {
			rejected := scheduler.EnginePortsExhausted(node.DisplayName(), r.Start, r.End)
			return nil, &rejected
		}
	}
	return out, nil
}

func jsonInts(v []int) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// jsonStrings encodes an identity list for storage; an empty list is stored
// as "" so a node whose prober reports no card identity reads as "unbound"
// rather than "bound to nothing".
func jsonStrings(v []string) string {
	if len(v) == 0 {
		return ""
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func parseInts(s string) []int {
	if s == "" {
		return nil
	}
	var v []int
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return nil
	}
	return v
}
