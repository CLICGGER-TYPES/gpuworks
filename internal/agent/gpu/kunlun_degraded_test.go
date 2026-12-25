package gpu

import (
	"os"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

func TestKunlunStuckCardRefusesDeviceGrant(t *testing.T) {
	p, raw := kunlunFixture(t)
	captured, err := os.ReadFile("testdata/kunlun-p800-sensor-fault.xml")
	if err != nil {
		t.Fatal(err)
	}
	// Map the capture's two BDFs to the existing mock sysfs device paths.
	fault := strings.NewReplacer("00000000:01:00.0", "00000000:07:00.0", "00000000:21:00.0", "00000000:09:00.0").Replace(string(captured))
	const temp = "<xpu_temp>47 C</xpu_temp>"
	const tempError = "<xpu_temp>Unknown Error</xpu_temp>"
	sensorFailure := strings.NewReplacer(
		"<current_link_gen>Unknown Error</current_link_gen>", "<current_link_gen>3</current_link_gen>",
		"<current_link_width>Unknown Error</current_link_width>", "<current_link_width>16x</current_link_width>",
		"<xpu_util>100 %</xpu_util>", "<xpu_util>0 %</xpu_util>",
		"<power_draw>350.00 W</power_draw>", "<power_draw>78.00 W</power_draw>",
	).Replace(fault)
	healthy := strings.Replace(sensorFailure, tempError, temp, 1)
	*raw = healthy
	target := runtime.TargetNamed(runtime.DriverDocker)
	if _, err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	*raw = fault
	// The card may have failed since the last successful inventory report.
	refused := p.RuntimeInjectionForDriver([]int{0, 1}, target)
	if refused.Failure == nil || refused.Failure.Code != proto.ErrorAcceleratorDeviceUnavailable || len(refused.Grant.Devices) != 0 || len(refused.Env) != 0 {
		t.Fatalf("fresh fault allowed a partial device grant: %+v", refused)
	}
	cards, err := p.Probe(t.Context())
	if err != nil || len(cards) != 2 || !cards[0].Healthy || cards[1].Index != 1 || cards[1].Healthy ||
		cards[1].HealthCode != accelerator.HealthVendorFault ||
		!strings.Contains(cards[1].HealthMessage, "temperature.xpu_temp=Unknown Error") {
		t.Fatalf("fault should quarantine only card 1: %+v, %v", cards, err)
	}
	if got := p.RuntimeInjectionForDriver([]int{0}, target); got.UnsupportedReason != "" || len(got.Grant.Devices) != 2 {
		t.Fatalf("healthy card and its control device lost their grant: %+v", got)
	}
	if got := p.RuntimeInjectionForDriver([]int{1}, target); got.Failure == nil || got.Failure.Code != proto.ErrorAcceleratorDeviceUnavailable || len(got.Grant.Devices) != 0 {
		t.Fatalf("single-card replica could still get the faulted card: %+v", got)
	}
	// An isolated sensor error should only degrade telemetry.
	*raw = sensorFailure
	cards, err = p.Probe(t.Context())
	if err != nil || len(cards) != 2 || cards[1].HealthCode != accelerator.HealthTelemetryUnavailable {
		t.Fatalf("isolated sensor error should only degrade telemetry: %+v, %v", cards, err)
	}
	if got := p.RuntimeInjectionForDriver([]int{1}, target); got.Failure != nil || len(got.Grant.Devices) != 2 {
		t.Fatalf("isolated sensor error should still allow the card: %+v", got)
	}
	*raw = healthy
	cards, err = p.Probe(t.Context())
	if err != nil || len(cards) != 2 || !cards[1].Healthy {
		t.Fatalf("card 1 should report healthy when the readings recover: %+v, %v", cards, err)
	}
	if got := p.RuntimeInjectionForDriver([]int{1}, target); got.UnsupportedReason != "" || len(got.Grant.Devices) != 2 || got.Env["XPU_VISIBLE_DEVICES"] != "0" {
		t.Fatalf("card 1 should be usable again after the reported fault clears: %+v", got)
	}
}

// A lone failed PCIe link query is a telemetry warning, not a silent OK: the
// full-fault predicate needs both link readings and the temperature, so each
// half must still surface on its own while the card stays schedulable.
func TestKunlunPCIeReadErrorDegradesTelemetry(t *testing.T) {
	captured, err := os.ReadFile("testdata/kunlun-p800-sensor-fault.xml")
	if err != nil {
		t.Fatal(err)
	}
	// Map the capture's two BDFs to the existing mock sysfs device paths and
	// make the second card healthy: valid temperature and link readings.
	healthy := strings.NewReplacer(
		"00000000:01:00.0", "00000000:07:00.0",
		"00000000:21:00.0", "00000000:09:00.0",
		"<current_link_gen>Unknown Error</current_link_gen>", "<current_link_gen>3</current_link_gen>",
		"<current_link_width>Unknown Error</current_link_width>", "<current_link_width>16x</current_link_width>",
		"<xpu_util>100 %</xpu_util>", "<xpu_util>0 %</xpu_util>",
		"<power_draw>350.00 W</power_draw>", "<power_draw>77.00 W</power_draw>",
		"<xpu_temp>Unknown Error</xpu_temp>", "<xpu_temp>47 C</xpu_temp>",
	).Replace(string(captured))
	const card = "00000000:09:00.0"
	target := runtime.TargetNamed(runtime.DriverDocker)
	for _, tc := range []struct {
		name, from, to, field string
	}{
		{"generation", "<current_link_gen>3</current_link_gen>", "<current_link_gen>Unknown Error</current_link_gen>", "pci.current_link_gen"},
		{"width", "<current_link_width>16x</current_link_width>", "<current_link_width>Unknown Error</current_link_width>", "pci.current_link_width"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, raw := kunlunFixture(t)
			*raw = editKunlunCard(t, healthy, card, tc.from, tc.to)
			cards, err := p.Probe(t.Context())
			if err != nil || len(cards) != 2 {
				t.Fatalf("probe: %+v, %v", cards, err)
			}
			got := cards[1]
			if got.HealthCode != accelerator.HealthTelemetryUnavailable || got.HealthStatus != accelerator.HealthWarning ||
				!got.Healthy || !strings.Contains(got.HealthMessage, tc.field+"=Unknown Error") {
				t.Fatalf("a lone PCIe read failure should warn, stay schedulable, and name %s: %+v", tc.field, got)
			}
			inj := p.RuntimeInjectionForDriver([]int{1}, target)
			if inj.Failure != nil || inj.UnsupportedReason != "" || len(inj.Grant.Devices) != 2 {
				t.Fatalf("telemetry warning should still grant the card: %+v", inj)
			}
		})
	}
}

// editKunlunCard replaces old with new inside one card's <xpu> block, so the
// two cards' identical readings can be changed independently.
func editKunlunCard(t *testing.T, doc, bdf, old, new string) string {
	t.Helper()
	open := "<xpu id=\"" + bdf + "\">"
	start := strings.Index(doc, open)
	if start < 0 {
		t.Fatalf("card %s not found", bdf)
	}
	rel := strings.Index(doc[start:], "</xpu>")
	if rel < 0 {
		t.Fatalf("card %s not closed", bdf)
	}
	end := start + rel + len("</xpu>")
	block := doc[start:end]
	if !strings.Contains(block, old) {
		t.Fatalf("card %s has no %q", bdf, old)
	}
	return doc[:start] + strings.Replace(block, old, new, 1) + doc[end:]
}

func TestKunlunDegradesTelemetryWithoutWeakeningIdentityChecks(t *testing.T) {
	for _, field := range []struct {
		from, to, code, status, evidence string
		schedulable                      bool
	}{
		{"<uuid>GPU-fixture-1</uuid>", "<uuid></uuid>", accelerator.HealthInventoryInvalid, accelerator.HealthError, "card_validation", false},
		{"<total>98304 MiB</total>", "<total>N/A</total>", accelerator.HealthInventoryInvalid, accelerator.HealthError, "fb_memory_usage.total", false},
		{"<dram_uncorrectable>0</dram_uncorrectable>", "<dram_uncorrectable>N/A</dram_uncorrectable>", accelerator.HealthTelemetryUnavailable, accelerator.HealthWarning, "ecc_errors.volatile.dram_uncorrectable", true},
	} {
		t.Run(field.to, func(t *testing.T) {
			p, raw := kunlunFixture(t)
			changed := strings.Replace(*raw, field.from, field.to, 1)
			if changed == *raw {
				t.Fatalf("fixture has no %q", field.from)
			}
			*raw = changed
			cards, err := p.Probe(t.Context())
			if err != nil || len(cards) != 2 || !cards[1].Healthy || !p.Available() {
				t.Fatal(cards, err)
			}
			card := cards[0]
			if card.Healthy != field.schedulable || card.HealthCode != field.code || card.HealthStatus != field.status || !strings.Contains(card.HealthMessage, field.evidence) {
				t.Fatalf("health fields: %+v, want healthy=%v code=%q status=%q evidence=%q", card, field.schedulable, field.code, field.status, field.evidence)
			}
			injection := p.RuntimeInjectionForDriver([]int{0}, runtime.TargetNamed("docker"))
			if field.schedulable {
				if injection.UnsupportedReason != "" || len(injection.Grant.DockerDeviceArgs()) == 0 {
					t.Fatalf("ECC warning denied injection: %+v", injection)
				}
			} else if injection.UnsupportedReason != "invalid or duplicate Kunlun device selection" || len(injection.Grant.DockerDeviceArgs()) != 0 {
				t.Fatalf("invalid identity authorized: %+v", injection)
			}
			if reason := p.RuntimeInjectionForDriver([]int{1}, runtime.TargetNamed("docker")).UnsupportedReason; reason != "" {
				t.Fatal(reason)
			}
		})
	}
}

func TestKunlunMissingCLIRowUsesPCIRoster(t *testing.T) {
	p, raw := kunlunFixture(t)
	p.hostRoot = pciHost(t,
		pciFunction{bdf: "0000:07:00.0", vendor: "0x2057", device: "0x3686", class: "0x078000", driver: "kunlun"},
		pciFunction{bdf: "0000:09:00.0", vendor: "0x2057", device: "0x3686", class: "0x078000", driver: "kunlun"})
	start := strings.LastIndex(*raw, "<xpu ")
	end := strings.Index((*raw)[start:], "</xpu>") + start + len("</xpu>")
	*raw = (*raw)[:start] + (*raw)[end:]
	cards, err := p.Probe(t.Context())
	if err != nil || len(cards) != 2 || !cards[0].Healthy || cards[1].HealthCode != accelerator.HealthDriverInitFailed {
		t.Fatal(cards, err)
	}
}

func TestKunlunRuntimePlatformCheckIsHermetic(t *testing.T) {
	for _, host := range []accelerator.HostRuntime{{OS: "linux", Arch: "arm64"}, {OS: "darwin", Arch: "amd64"}, {OS: "windows", Arch: "amd64"}} {
		p, _ := kunlunFixture(t)
		p.platform = func() accelerator.HostRuntime { return host }
		p.command = nil
		p.lookPath = func(string) (string, error) { t.Fatal("unsupported host invoked CLI"); return "", os.ErrNotExist }
		if got := p.RuntimeInjection([]int{0}); !strings.Contains(got.UnsupportedReason, "runtime_unsupported") {
			t.Fatal(got)
		}
	}
}

func TestKunlunCapturedIdleInventory(t *testing.T) {
	p, raw := kunlunFixture(t)
	data, err := os.ReadFile("testdata/kunlun-p800-idle-captured.xml")
	if err != nil {
		t.Fatal(err)
	}
	*raw = string(data)
	cards, err := p.Probe(t.Context())
	if err != nil || len(cards) != 8 {
		t.Fatal(cards, err)
	}
	procs, err := p.ComputeProcesses(t.Context())
	if err != nil || len(procs) != 0 {
		t.Fatal(procs, err)
	}
}

// Synthetic corruption: two differently formatted minors identify one device.
func TestKunlunDuplicateNumericMinorDoesNotAuthorizeEitherCard(t *testing.T) {
	p, raw := kunlunFixture(t)
	*raw = strings.Replace(*raw, "<minor_number>1</minor_number>", "<minor_number>00</minor_number>", 1)
	cards, err := p.Probe(t.Context())
	if err != nil || len(cards) != 2 || cards[0].Healthy || cards[1].Healthy {
		t.Fatal(cards, err)
	}
	if got := p.RuntimeInjectionForDriver([]int{0}, runtime.TargetNamed("docker")); got.UnsupportedReason == "" {
		t.Fatal("duplicate numeric device identity authorized")
	}
}

func TestKunlunZeroMemoryProcessStillReportsOccupation(t *testing.T) {
	p, raw := kunlunFixture(t)
	*raw = strings.Replace(*raw, "<processes/>", "<processes><process_info><pid>1234</pid><process_name>worker</process_name><used_memory>0 MiB</used_memory></process_info></processes>", 1)
	processes, err := p.ComputeProcesses(t.Context())
	if err != nil || len(processes) != 1 || processes[0].PID != 1234 || processes[0].PCIeBDF != "0000:07:00.0" || processes[0].MemoryBytes != 0 {
		t.Fatal(processes, err)
	}
}

// Synthetic missing-row output without PCI sysfs: retain known identities,
// surface the count mismatch, and never invent the missing card's identity.
func TestKunlunIncompleteInventoryWithoutSysfsIsVisible(t *testing.T) {
	p, raw := kunlunFixture(t)
	p.hostRoot = t.TempDir()
	start := strings.LastIndex(*raw, "<xpu ")
	end := strings.Index((*raw)[start:], "</xpu>") + start + len("</xpu>")
	*raw = (*raw)[:start] + (*raw)[end:]
	cards, err := p.Probe(t.Context())
	if err != nil || len(cards) != 1 {
		t.Fatalf("cards=%+v err=%v", cards, err)
	}
	card := cards[0]
	if !card.Healthy || card.HealthCode != accelerator.HealthInventoryIncomplete || card.HealthStatus != accelerator.HealthWarning || !strings.Contains(card.HealthMessage, "attached_xpus=2") || !strings.Contains(card.HealthMessage, "inventory_rows=1") {
		t.Fatalf("incomplete inventory lost its diagnostic or valid card: %+v", card)
	}
	if inj := p.RuntimeInjectionForDriver([]int{0}, runtime.TargetNamed("docker")); inj.UnsupportedReason != "" {
		t.Fatal(inj.UnsupportedReason)
	}
	*raw = strings.Replace(*raw, "<dram_uncorrectable>0</dram_uncorrectable>", "<dram_uncorrectable>1</dram_uncorrectable>", 1)
	cards, err = p.Probe(t.Context())
	if err != nil || len(cards) != 1 || cards[0].Healthy || cards[0].HealthCode != accelerator.HealthMemoryUncorrectable {
		t.Fatalf("warning hid ECC error: %+v %v", cards, err)
	}
}
