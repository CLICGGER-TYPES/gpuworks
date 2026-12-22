package gpu

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Reduced from the 2026-12-22 two-host 950DT capture (port matrix and
// device -> local ID -> peer). JSON shape follows HCOMM's 1d_16p_mesh_topo
// ranktable and topo fixtures. Endpoint identifiers are synthetic.
const ubMatrix = `
| 1 | 8 | 200 | ETH | DOWN | Optical |
| 0 | 1 | 400 | UB | UP | Optical |
| 0 | 2 | 400 | UB | DOWN | Optical |
`
const ubRootSample = `{"version":"2.0","topo_file_path":"/usr/local/Ascend/driver/topo/fixture.json","rank_list":[
{"device_id":0,"local_id":8,"level_list":[{"net_layer":0,"net_instance_id":"pod-1","rank_addr_list":[
{"addr_type":"EID","addr":"000000000000000000000000df000002","ports":["0/1"]},
{"addr_type":"EID","addr":"000000000000000000000000df000003","ports":["0/2"]}]}]}]}`
const ubTopo = `{"edge_list":[
{"net_layer":0,"link_type":"PEER2PEER","topo_type":"1DMESH","local_a":0,"local_a_ports":["0/1"],"local_b":8,"local_b_ports":["0/1"],"protocols":["UB_CTP","UB_MEM"]},
{"net_layer":0,"link_type":"PEER2PEER","topo_type":"1DMESH","local_a":8,"local_a_ports":["0/2"],"local_b":3,"local_b_ports":["0/5"],"protocols":["UB_CTP"]}]}`

func ubFixture(t *testing.T, root, topo string) *AscendProber {
	t.Helper()
	dir := t.TempDir()
	for path, contents := range map[string]string{"etc/hccl_rootinfo.json": root, "usr/local/Ascend/driver/topo/fixture.json": topo} {
		if contents == "" {
			continue
		}
		name := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	info := readNPUFixture(t, "npu-smi-info-950dt.txt")
	mapping := readNPUFixture(t, "npu-smi-info-m-950dt.txt")
	return &AscendProber{hostRoot: dir, runner: func(_ context.Context, args ...string) (string, error) {
		if strings.Join(args, " ") == "info -m" {
			return mapping, nil
		}
		return info, nil
	}, hccn: func(_ context.Context, args ...string) (string, error) {
		if strings.Join(args, " ") == "-g -dev_info -i 0" {
			return ubMatrix, nil
		}
		if len(args) > 0 && args[0] == "-i" {
			return "Invalid input: Invalid operation mode. Required: -g (GET) / -s (SET) / -t (TEST)", errors.New("exit status 2")
		}
		return "", errors.New("device query failed")
	}}
}

func TestAscendUBInventory(t *testing.T) {
	p := ubFixture(t, ubRootSample, ubTopo)
	ports := p.AcceleratorPorts(t.Context())
	if len(ports) != 1 || ports[0].Name != "npu0" || ports[0].IP != "" || ports[0].HCCSIP != "" {
		t.Fatalf("wrong inventory: %+v", ports)
	}
	data, err := json.Marshal(ports[0])
	if err != nil || !strings.Contains(string(data), "000000000000000000000000df000002") {
		t.Fatalf("missing UB endpoint: %s %v", data, err)
	}
}

// 2026-12-22 hccn_tool -h -ub_ping, command trace and recv output.
// The driver takes the eight hexadecimal groups of the rootinfo EID.
func TestAscendUBPing(t *testing.T) {
	p := ubFixture(t, ubRootSample, ubTopo)
	p.AcceleratorPorts(t.Context())
	calls := 0
	p.hccn = func(_ context.Context, args ...string) (string, error) {
		calls++
		if got := strings.Join(args, " "); got != "-t -ub_ping -i 0 -src_eid 0000:0000:0000:0000:0000:0000:df00:0002 -dst_eid 0000:0000:0000:0000:0000:0000:df00:0004 -cnt 1 -pkt 64" {
			t.Fatalf("incorrect args: %s", got)
		}
		return "recv seq:0,time:0.406000ms\n1 packets transmitted, 1 received, 0.00% packet loss\n", nil
	}
	probe := proto.AcceleratorPingProbe{Card: "npu0", SourceEID: "000000000000000000000000df000002", Target: "000000000000000000000000df000004"}
	rtt, err := p.PingAcceleratorPortProtocol(t.Context(), probe, "ub", time.Second)
	if err != nil || rtt != 0.406 {
		t.Fatalf("got %v %v", rtt, err)
	}
	for _, bad := range []string{"", "abc", "192.0.2.1", "000000000000000000000000df000003", "000000000000000000000000df000099"} {
		probe.SourceEID = bad
		if _, err := p.PingAcceleratorPortProtocol(t.Context(), probe, "ub", time.Second); err == nil {
			t.Errorf("accepted invalid or inactive source %q", bad)
		}
	}
	if calls != 1 {
		t.Fatalf("invalid probes ran the CLI: %d calls", calls)
	}
}

func TestAscendUBTelemetryAndCache(t *testing.T) {
	p := ubFixture(t, ubRootSample, ubTopo)
	first := p.AcceleratorPorts(t.Context())
	if len(first) != 1 || first[0].UB == nil {
		t.Fatal("missing UB card")
	}
	c := first[0].UB
	if c.Domain != "pod-1" || c.LocalID != 8 || len(c.Ports) != 2 || c.Ports[0].PeerID != 0 || c.Ports[0].PeerPort != "0/1" || c.Ports[0].SpeedGbps != 400 || c.Ports[1].State != "DOWN" || c.Ports[1].PeerID != 3 || c.Ports[1].PeerPort != "0/5" {
		t.Fatalf("UB mapping = %+v", c)
	}
	c.Ports[0].EID = ""
	c.Domain = "changed"
	cached := p.AcceleratorPorts(t.Context())[0].UB
	if cached.Domain != "pod-1" || cached.Ports[0].EID == "" {
		t.Fatal("inventory cache aliases caller")
	}
}

func TestAscendUBUnresolved(t *testing.T) {
	for name, pair := range map[string][2]string{
		"missing root":          {"", ubTopo},
		"malformed root":        {"{", ubTopo},
		"bad version":           {strings.Replace(ubRootSample, "2.0", "1.0", 1), ubTopo},
		"missing topology":      {ubRootSample, ""},
		"unknown path":          {strings.Replace(ubRootSample, "/usr/local/Ascend/driver/topo", "/tmp", 1), ubTopo},
		"unsupported link type": {ubRootSample, strings.ReplaceAll(ubTopo, "PEER2PEER", "PEER2NET")},
		"other protocol":        {ubRootSample, strings.ReplaceAll(ubTopo, "UB_CTP", "UBOE")},
		"ambiguous edges":       {ubRootSample, strings.ReplaceAll(ubTopo, "0/2", "0/1")},
		"invalid EID":           {strings.ReplaceAll(ubRootSample, "df00", "ZZZZ"), ubTopo},
	} {
		t.Run(name, func(t *testing.T) {
			p := ubFixture(t, pair[0], pair[1])
			ports := p.AcceleratorPorts(t.Context())
			if len(ports) != 1 || ports[0].UB == nil || len(ports[0].UB.Ports) != 2 {
				t.Fatal("lost observed port states")
			}
			for _, port := range ports[0].UB.Ports {
				if port.EID != "" {
					t.Fatalf("reported unmapped link %+v", port)
				}
			}
		})
	}
}

// Keep the 910B4 IP and HCCS vNIC responses from ascend_ports_test.go
// available independently of dev_info. Their coexistence with v2 rootinfo
// is a compatibility scenario, not a claim about a particular driver.
func TestAscendUBLegacyAndQueryErrors(t *testing.T) {
	for _, tc := range []struct {
		name, matrix string
		err          error
		wantUB       bool
	}{
		{"legacy", "Get invalid major cmd.", errors.New("unsupported"), false},
		{"timeout", "", context.DeadlineExceeded, false},
		{"garbled", "| 1 | a | 400 | UB | UP | Optical |", nil, false},
		{"ethernet only", "| 1 | 9 | 200 | ETH | UP | Optical |", nil, false},
		{"both", ubMatrix, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := ubFixture(t, ubRootSample, ubTopo)
			card := hccnCard("192.0.2.9", "UP", "200000 Mb/s")
			card["-vnic"] = "vnic link status: UP\nvnic ipaddr:192.0.2.10\nvnic netmask:255.0.0.0\n"
			f := &fakeHCCN{cards: map[string]map[string]string{"0": card}}
			p.hccn = func(ctx context.Context, args ...string) (string, error) {
				if hccnKey(args) != "hccn_tool -i 0" {
					return "", errors.New("unavailable")
				}
				if args[0] == "-g" {
					return tc.matrix, tc.err
				}
				return f.run(ctx, args...)
			}
			ports := p.AcceleratorPorts(t.Context())
			if len(ports) != 1 || ports[0].IP != "192.0.2.9" || ports[0].HCCSIP != "192.0.2.10" || ports[0].HCCSState != "UP" || len(f.calls) != 4 {
				t.Fatalf("lost legacy inventory: %+v calls=%v", ports, f.calls)
			}
			if (ports[0].UB != nil) != tc.wantUB {
				t.Fatal("unexpected UB inventory")
			}
		})
	}
}

// The 950DT sample rejects -i as the first argument. Never retry an
// unsupported syntax on each refresh or fabricate legacy ports on error.
func TestAscendUBModeRejection(t *testing.T) {
	p := ubFixture(t, ubRootSample, ubTopo)
	run := p.hccn
	var legacy, modern int
	p.hccn = func(ctx context.Context, args ...string) (string, error) {
		if hccnKey(args) != "hccn_tool -i 0" {
			return run(ctx, args...)
		}
		if args[0] == "-i" {
			legacy++
		} else {
			modern++
		}
		if modern == 2 {
			return "", context.DeadlineExceeded
		}
		return run(ctx, args...)
	}
	p.portsTTL = time.Nanosecond
	for i := range 3 {
		ports := p.AcceleratorPorts(t.Context())
		if i == 1 {
			if len(ports) != 0 {
				t.Fatal("fabricated ports after timeout")
			}
		} else if len(ports) != 1 || ports[0].UB == nil || ports[0].IP != "" {
			t.Fatalf("refresh %d: %+v", i, ports)
		}
	}
	if legacy != 1 || modern != 3 {
		t.Fatalf("legacy=%d modern=%d", legacy, modern)
	}
}

func TestAscendUBToolReplacement(t *testing.T) {
	dir := t.TempDir()
	tool := func(name string) os.FileInfo {
		f, err := os.CreateTemp(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	first := tool("original")
	card := ascendCard{tool: first, legacyRejected: true}
	card.updateTool(first)
	if !card.legacyRejected {
		t.Fatal("forgot rejection for unchanged command")
	}
	card.updateTool(tool("replacement"))
	if card.legacyRejected {
		t.Fatal("did not recheck syntax after replacement")
	}
}

func TestAscendUBVNICWithoutRoCE(t *testing.T) {
	p := ubFixture(t, ubRootSample, ubTopo)
	p.hccn = func(_ context.Context, args ...string) (string, error) {
		if strings.Join(args, " ") == "-i 0 -vnic -g" {
			return "vnic link status: UP\nvnic ipaddr:192.0.2.10\nvnic netmask:255.0.0.0\n", nil
		}
		return "", context.DeadlineExceeded
	}
	ports := p.AcceleratorPorts(t.Context())
	if len(ports) != 1 || ports[0].HCCSIP != "192.0.2.10" || ports[0].IP != "" || ports[0].UB != nil {
		t.Fatalf("wrong HCCS-only inventory: %+v", ports)
	}
}

func TestAscendUBEIDSpelling(t *testing.T) {
	const a = "000000000000000000000000df000001"
	const b = "000000000000000000000000df000002"
	c := &proto.UBCard{Domain: "pod", Ports: []proto.UBPort{{State: "UP", EID: a, PeerPort: "0/1"}}}
	probe := proto.AcceleratorPingProbe{SourceEID: "0x" + strings.ToUpper(a), Target: strings.ToUpper(b)}
	args, err := ubPingArgs(0, c, probe)
	if err != nil || !strings.Contains(strings.Join(args, " "), "df00:0001 -dst_eid 0000:0000:0000:0000:0000:0000:df00:0002") {
		t.Fatalf("%v %v", args, err)
	}
	probe.SourceEID = a
	probe.Target = "0x" + strings.ToUpper(a)
	if _, err := ubPingArgs(0, c, probe); err == nil {
		t.Fatal("accepted a self ping with different spelling")
	}
	c.Ports[0].EID = "0x" + strings.ToUpper(a)
	probe.Target = b
	if _, err := ubPingArgs(0, c, probe); err != nil {
		t.Fatalf("link lookup: %v", err)
	}
}
