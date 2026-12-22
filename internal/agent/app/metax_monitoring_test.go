package app

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/proto"
)

func TestMetaXMonitoringDoesNotRunRuntimeChecks(t *testing.T) {
	if _, ok := gpu.HostRuntimeCheckFor(accelerator.VendorMetaX); ok {
		t.Fatal("MetaX has an active host runtime checker")
	}
	card := proto.GPUInfo{Index: 0, UUID: "GPU-test", PCIeBDF: "0000:0f:00.0", Vendor: accelerator.VendorMetaX, Healthy: true, HealthStatus: accelerator.HealthOK}
	prober := realNVIDIAProber{&gpu.FixedProber{VendorName: accelerator.VendorMetaX, GPUs: []proto.GPUInfo{card}}}
	n := newNodeRuntime(slog.New(slog.DiscardHandler), nil, t.TempDir(), "none", prober, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n.cardWork().startCardSmoke(ctx)
	if n.cards.smoke.Load() != nil {
		t.Fatal("MetaX started a periodic runtime checker")
	}
	for range 2 {
		cards := []proto.GPUInfo{card}
		n.CardHealthFindings(ctx, cards, true)
		if _, ok := checksOf(cards[0])[accelerator.CheckRuntime]; ok {
			t.Fatalf("runtime check reported despite no runner: %+v", cards[0].Checks)
		}
	}
	report := proto.DoctorReport{Accelerators: &proto.DoctorAccelerators{Vendor: accelerator.VendorMetaX}}
	doctorCardRuntimeChecks(ctx, &report, []proto.GPUInfo{card})
	if len(report.Facts) != 0 || len(report.Findings) != 0 {
		t.Fatalf("Doctor reported an unrun runtime check: %+v", report)
	}
	ident := accelerator.CardIdent(card.UUID, card.PCIeBDF)
	detail, err := n.cardWork().recheckCard(ctx, ident)
	if err != nil || detail.Last == nil || detail.Last.Status != proto.CheckSkip || detail.Last.Code != proto.CardCheckSkipUnavailable {
		t.Fatalf("recheck without runner = %+v, %v", detail, err)
	}
}

func TestMetaXDoctorReportsVendorFindingWithoutRuntimeClaim(t *testing.T) {
	card := proto.GPUInfo{
		Index: 0, UUID: "GPU-test", PCIeBDF: "0000:0f:00.0", Vendor: accelerator.VendorMetaX,
		Healthy: false, HealthStatus: accelerator.HealthError, HealthCode: accelerator.HealthVendorFault,
		HealthMessage: "state=Unavailable\nreason=ECC fault",
	}
	prober := &gpu.FixedProber{VendorName: accelerator.VendorMetaX, GPUs: []proto.GPUInfo{card}}
	var report proto.DoctorReport
	doctorAccelerators(context.Background(), &report, prober)
	text := renderDoctorText(report)
	for _, want := range []string{"VENDOR_HEALTH_FAULT", "the vendor tool reports an alarm or critical fault", "reason = ECC fault", "mx-smi -L"} {
		if !strings.Contains(text, want) {
			t.Fatalf("doctor output lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "could not create a context") {
		t.Fatalf("doctor claimed an unrun runtime check: %s", text)
	}
}
