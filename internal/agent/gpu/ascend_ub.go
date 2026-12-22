package gpu

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
)

// HCOMM v2 describes devices in rank_list, but names each end of a
// PEER2PEER edge by its domain-local ID and port, not by device_id.
type ubRoot struct {
	Version  string `json:"version"`
	TopoFile string `json:"topo_file_path"`
	Ranks    []struct {
		Device *int `json:"device_id"`
		Local  *int `json:"local_id"`
		Levels []struct {
			Layer     int    `json:"net_layer"`
			Domain    string `json:"net_instance_id"`
			Addresses []struct {
				Type  string   `json:"addr_type"`
				EID   string   `json:"addr"`
				Ports []string `json:"ports"`
			} `json:"rank_addr_list"`
		} `json:"level_list"`
	} `json:"rank_list"`
}

type ubEdges struct {
	Edges []struct {
		Layer     int      `json:"net_layer"`
		Link      string   `json:"link_type"`
		Type      string   `json:"topo_type"`
		Protocols []string `json:"protocols"`
		A         *int     `json:"local_a"`
		B         *int     `json:"local_b"`
		APorts    []string `json:"local_a_ports"`
		BPorts    []string `json:"local_b_ports"`
	} `json:"edge_list"`
}

type ubEnd struct {
	id   int
	port string
}

type ubTopology struct {
	root  ubRoot
	peers map[ubEnd]ubEnd
}

func (p *AscendProber) readUBTopology() *ubTopology {
	read := func(path string) ([]byte, error) { return readTool(filepath.Join("/", p.hostRoot, path)) }
	raw, err := read(accelerator.AscendRootInfo)
	t := &ubTopology{}
	if err != nil || json.Unmarshal(raw, &t.root) != nil || t.root.Version != "2.0" {
		return nil
	}
	path := filepath.Clean(t.root.TopoFile)
	if !strings.HasPrefix(path, accelerator.AscendTopologyDir+"/") || filepath.Ext(path) != ".json" {
		return t
	}
	raw, err = read(path)
	var edges ubEdges
	if err != nil || json.Unmarshal(raw, &edges) != nil {
		return t
	}
	t.peers = make(map[ubEnd]ubEnd)
	for _, edge := range edges.Edges {
		if edge.Layer != 0 || edge.Type != "1DMESH" || edge.Link != "PEER2PEER" || !slices.Contains(edge.Protocols, "UB_CTP") ||
			edge.A == nil || edge.B == nil || *edge.A == *edge.B || len(edge.APorts) != 1 || len(edge.BPorts) != 1 {
			continue
		}
		a, b := ubEnd{*edge.A, edge.APorts[0]}, ubEnd{*edge.B, edge.BPorts[0]}
		if _, seen := t.peers[a]; seen {
			t.peers = nil
			break
		}
		if _, seen := t.peers[b]; seen {
			t.peers = nil
			break
		}
		t.peers[a], t.peers[b] = b, a
	}
	return t
}

// A v2 topology says nothing about the availability of IP and HCCS.
// Query the two interfaces independently and merge by device index.
func (c *ascendCard) probe(ctx context.Context, run ascendCommandRunner, index int, t *ubTopology) *proto.AcceleratorPort {
	id := strconv.Itoa(index)
	var legacy *proto.AcceleratorPort
	if !c.legacyRejected {
		address, err := run(ctx, "-i", id, "-ip", "-g")
		c.legacyRejected = strings.Contains(address, "Invalid operation mode")
		if !c.legacyRejected {
			if err != nil {
				address = ""
			}
			legacy = legacyAscendPort(ctx, run, index, address)
		}
	}
	if t == nil && !c.legacyRejected {
		return legacy
	}
	// Even without rootinfo a mode-first tool can report physical ports.
	out, err := run(ctx, "-g", "-dev_info", "-i", id)
	device := t.devicePort(index, out, err)
	if legacy == nil {
		return device
	}
	if device != nil {
		legacy.UB = device.UB
	}
	return legacy
}

func (t *ubTopology) devicePort(index int, out string, err error) *proto.AcceleratorPort {
	if err != nil {
		return nil
	}
	card := &proto.UBCard{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 8 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		die, e1 := strconv.ParseUint(f[1], 10, 32)
		port, e2 := strconv.ParseUint(f[2], 10, 32)
		speed, e3 := strconv.ParseUint(f[3], 10, 32)
		if e1 != nil || e2 != nil || e3 != nil || f[4] != "UB" || (f[5] != "UP" && f[5] != "DOWN") {
			continue
		}
		card.Ports = append(card.Ports, proto.UBPort{Port: strconv.FormatUint(die, 10) + "/" + strconv.FormatUint(port, 10), State: f[5], SpeedGbps: float64(speed)})
	}
	if len(card.Ports) == 0 {
		return nil
	}
	if t != nil {
		t.bind(index, card)
	}
	return &proto.AcceleratorPort{Name: accelerator.PortRailName(accelerator.VendorAscend, index), Index: index, UB: card}
}

func (t *ubTopology) bind(index int, card *proto.UBCard) {
	byPort := make(map[string]string)
	for _, r := range t.root.Ranks {
		if r.Device == nil || *r.Device != index || r.Local == nil || *r.Local < 0 {
			continue
		}
		for _, level := range r.Levels {
			if level.Layer != 0 || level.Domain == "" {
				continue
			}
			if card.Domain != "" {
				card.Domain = ""
				return
			}
			card.Domain, card.LocalID = level.Domain, *r.Local
			for _, a := range level.Addresses {
				eid := normalizeEID(a.EID)
				if a.Type != "EID" || len(a.Ports) != 1 || eid == "" {
					continue
				}
				port := a.Ports[0]
				if _, dup := byPort[port]; dup {
					card.Domain = ""
					return
				}
				byPort[port] = eid
			}
		}
	}
	for i := range card.Ports {
		p := &card.Ports[i]
		if peer, ok := t.peers[ubEnd{card.LocalID, p.Port}]; ok && byPort[p.Port] != "" {
			p.EID, p.PeerID, p.PeerPort = byPort[p.Port], peer.id, peer.port
		}
	}
}

// normalizeEID returns the canonical 16-byte address, or "" for an
// invalid or unspecified endpoint. Compare the same form we pass to the CLI.
func normalizeEID(eid string) string {
	raw := strings.TrimPrefix(strings.ToLower(eid), "0x")
	if len(raw) != 32 || strings.Trim(raw, "0") == "" {
		return ""
	}
	if _, err := hex.DecodeString(raw); err != nil {
		return ""
	}
	return raw
}

func clonePorts(ports []proto.AcceleratorPort) []proto.AcceleratorPort {
	out := append([]proto.AcceleratorPort(nil), ports...)
	for i, p := range out {
		if p.UB != nil {
			card := *p.UB
			card.Ports = slices.Clone(card.Ports)
			out[i].UB = &card
		}
	}
	return out
}

// rootinfo has compact hexadecimal EIDs. hccn_tool -h -ub_ping specifies
// eight colon-separated groups, including leading zeroes.
func ubPingArgs(index int, card *proto.UBCard, probe proto.AcceleratorPingProbe) ([]string, error) {
	src, dst := normalizeEID(probe.SourceEID), normalizeEID(probe.Target)
	if card == nil || card.Domain == "" || src == "" || dst == "" || src == dst {
		return nil, errors.New("invalid UB endpoints")
	}
	format := func(raw string) string {
		var parts []string
		for i := 0; i < len(raw); i += 4 {
			parts = append(parts, raw[i:i+4])
		}
		return strings.Join(parts, ":")
	}
	for _, link := range card.Ports {
		if link.State == "UP" && normalizeEID(link.EID) == src && link.PeerPort != "" {
			return []string{"-t", "-ub_ping", "-i", strconv.Itoa(index), "-src_eid", format(src), "-dst_eid", format(dst), "-cnt", "1", "-pkt", "64"}, nil
		}
	}
	return nil, ErrAcceleratorNoCard
}
