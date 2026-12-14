package gpu

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
)

// The per-card runtime check for Moore Threads. Unlike Ascend and PPU, whose
// hosts carry only the management library, a MUSA host carries the driver's
// user space itself: /usr/lib/x86_64-linux-gnu/libmusa.so is what the device
// grant binds into a container (mthreads_devices.go), so the check can ask
// the driver on the host and needs no runner image.
//
// Asking the driver is worth a check of its own because mthreads-gmi's
// verdict comes from the management library behind /dev/mtgpu.N, which is a
// different device node from the render node the compute runtime opens. A
// card whose management node answers "OK" can still refuse a context.

const (
	musaSmokeOKMarker          = "MUSA_DRIVER_SMOKE_OK"
	musaSmokeUnavailableMarker = "MUSA_DRIVER_SMOKE_UNAVAILABLE"
	musaSmokeCardMarker        = "MUSA_DRIVER_SMOKE_CARD_FAILED"
	musaSmokeTeardownMarker    = "MUSA_DRIVER_SMOKE_TEARDOWN"
)

// HostRuntimeCheck asks the MUSA driver for one card, named by its PCIe
// address because no MUSA tool honours a *_VISIBLE_DEVICES variable when it
// chooses which device nodes to open.
func (p *MooreThreadsProber) HostRuntimeCheck() HostRuntimeCheck {
	return HostRuntimeCheck{
		CLI:          "mthreads-gmi",
		Prerequisite: p.MUSASmokePrerequisite,
		Visible: func(g proto.GPUInfo) (string, bool) {
			address := strings.TrimSpace(g.PCIeBDF)
			return address, address != ""
		},
		Try: p.MUSARuntimeSmokeOn,
	}
}

// MUSASmokePrerequisite says why the per-card driver check cannot run on this
// host, or "". A host without python3, or whose driver library is the
// placeholder the vendor's packages sometimes leave behind, keeps the vendor
// CLI's verdict rather than having every card reported as failed.
func (p *MooreThreadsProber) MUSASmokePrerequisite() string {
	if _, err := lookCLI("python3"); err != nil {
		return "the Moore Threads runtime check needs python3, which is not installed on this node"
	}
	if _, err := p.musaSmokeLibrary(); err != nil {
		return "the Moore Threads runtime check needs the host's libmusa.so: " + err.Error()
	}
	return ""
}

// musaSmokeLibrary is the real driver library the host's symlink chain ends
// at, so the check loads exactly the file the device grant injects. A chain
// ending at a placeholder is rejected there and here alike.
func (p *MooreThreadsProber) musaSmokeLibrary() (string, error) {
	_, real, err := p.resolveMooreThreadsLib(filepath.Join(mooreThreadsLibDir, "libmusa.so"))
	if err != nil {
		return "", err
	}
	return real, nil
}

// MUSARuntimeSmokeOn takes the card at a PCIe address and gives it back.
func (p *MooreThreadsProber) MUSARuntimeSmokeOn(ctx context.Context, address string) error {
	address = strings.TrimSpace(address)
	if address == "" {
		return &HostRuntimeUnavailableError{Reason: "the Moore Threads runtime check has no PCIe address for this card"}
	}
	library, err := p.musaSmokeLibrary()
	if err != nil {
		return &HostRuntimeUnavailableError{Reason: "the Moore Threads driver library could not be used on this host: " + err.Error()}
	}
	env := append(os.Environ(),
		"MUSA_SMOKE_LIBRARY="+library,
		"MUSA_SMOKE_PCI_ADDRESS="+address,
	)
	out, err := runRuntimeCheck(ctx, env, "python3", "-c", accelerator.MUSADriverSmokeScript)
	return musaSmokeVerdict(out, err)
}

// musaSmokeVerdict grades what the script printed and how it exited: only its
// own card marker blames the card.
func musaSmokeVerdict(out []byte, err error) error {
	if refused := stillRunning(err); refused != nil {
		return refused
	}
	text := string(out)
	if detail, ok := musaSmokeMarkerDetail(text, musaSmokeUnavailableMarker); ok {
		return &HostRuntimeUnavailableError{Reason: "the Moore Threads driver could not be used on this host: " + detail}
	}
	if detail, ok := musaSmokeMarkerDetail(text, musaSmokeCardMarker); ok {
		return fmt.Errorf("Moore Threads driver smoke failed: %s", detail)
	}
	if strings.Contains(text, musaSmokeOKMarker) {
		// The marker is printed only after the card was taken and given back,
		// so the question is answered. A teardown complaint or a non-zero
		// exit after it is the driver's unwinding, not the card's.
		if detail, ok := musaSmokeMarkerDetail(text, musaSmokeTeardownMarker); ok {
			slog.Info("Moore Threads runtime check passed but the driver complained while releasing the card", "detail", detail)
		}
		if err != nil {
			slog.Info("Moore Threads runtime check passed but the process exited abnormally", "exit", err.Error())
		}
		return nil
	}
	detail := strings.TrimSpace(text)
	if detail == "" && err != nil {
		detail = err.Error()
	}
	if detail == "" {
		detail = "the check printed nothing"
	}
	return &HostRuntimeUnavailableError{
		Reason: "the Moore Threads runtime check did not report a verdict: " + detail,
	}
}

// musaSmokeMarkerDetail is the detail the script printed after a marker.
func musaSmokeMarkerDetail(text, marker string) (string, bool) {
	for _, line := range strings.Split(text, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), marker+": ")
		if ok {
			return strings.TrimSpace(rest), true
		}
	}
	return "", false
}
