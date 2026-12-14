package gpu

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The verdict decides whether a failed check blames the card or the host, so
// each marker the script can print is covered, including the case where the
// driver complains only while giving the card back.
func TestMooreThreadsSmokeVerdictBlamesWhatFailed(t *testing.T) {
	exitErr := &exec.ExitError{}
	for name, test := range map[string]struct {
		out        string
		err        error
		wantOK     bool
		wantCard   bool
		wantDetail string
	}{
		"took the card and gave it back": {
			out:    "MUSA_DRIVER_SMOKE_OK: 0000:12:00.0\n",
			wantOK: true,
		},
		"the card refused a context": {
			out:        "MUSA_DRIVER_SMOKE_CARD_FAILED: muCtxCreate_v2=304\n",
			err:        exitErr,
			wantCard:   true,
			wantDetail: "muCtxCreate_v2=304",
		},
		"the host has no usable driver library": {
			out:        "MUSA_DRIVER_SMOKE_UNAVAILABLE: libmusa.so did not load: file too short\n",
			err:        exitErr,
			wantDetail: "file too short",
		},
		"the address names no card on this host": {
			out:        "MUSA_DRIVER_SMOKE_UNAVAILABLE: muDeviceGetByPCIBusId(0000:ff:00.0)=1\n",
			err:        exitErr,
			wantDetail: "muDeviceGetByPCIBusId(0000:ff:00.0)=1",
		},
		"a teardown complaint after the card answered is not the card's": {
			out: "MUSA_DRIVER_SMOKE_TEARDOWN: muCtxDestroy_v2=4\n" +
				"MUSA_DRIVER_SMOKE_OK: 0000:12:00.0\n",
			err:    exitErr,
			wantOK: true,
		},
		"no verdict at all is the host's": {
			out:        "",
			err:        errors.New("signal: killed"),
			wantDetail: "signal: killed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := musaSmokeVerdict([]byte(test.out), test.err)
			if test.wantOK {
				if err != nil {
					t.Fatalf("wanted the card to pass, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("wanted a failure")
			}
			_, host := err.(*HostRuntimeUnavailableError)
			if host == test.wantCard {
				t.Fatalf("wanted card=%v, got %v", test.wantCard, err)
			}
			if test.wantDetail != "" && !strings.Contains(err.Error(), test.wantDetail) {
				t.Fatalf("wanted %q in %v", test.wantDetail, err)
			}
		})
	}
}

// The card is named by its PCIe address because no MUSA tool honours a
// *_VISIBLE_DEVICES variable when it opens device nodes, so a card without
// one cannot be checked rather than being checked as some other card.
func TestMooreThreadsRuntimeCheckNamesTheCardByItsPCIeAddress(t *testing.T) {
	check := (&MooreThreadsProber{}).HostRuntimeCheck()
	if check.CLI != "mthreads-gmi" {
		t.Fatalf("the check should gate on the vendor CLI, got %q", check.CLI)
	}
	for name, test := range map[string]struct {
		card proto.GPUInfo
		want string
		ok   bool
	}{
		"an address identifies the card": {card: proto.GPUInfo{PCIeBDF: "0000:12:00.0", Index: 0}, want: "0000:12:00.0", ok: true},
		"blank is padded away":           {card: proto.GPUInfo{PCIeBDF: "  0000:13:00.0 ", Index: 1}, want: "0000:13:00.0", ok: true},
		"no address, no check":           {card: proto.GPUInfo{Index: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := check.Visible(test.card)
			if ok != test.ok || got != test.want {
				t.Fatalf("wanted %q/%v, got %q/%v", test.want, test.ok, got, ok)
			}
		})
	}
}

// A card with no address must be refused before the driver is opened: an
// empty address would otherwise reach muDeviceGetByPCIBusId as "".
func TestMooreThreadsRuntimeSmokeRefusesACardWithoutAnAddress(t *testing.T) {
	err := (&MooreThreadsProber{}).MUSARuntimeSmokeOn(t.Context(), "   ")
	if err == nil {
		t.Fatal("wanted a refusal")
	}
	if _, host := err.(*HostRuntimeUnavailableError); !host {
		t.Fatalf("a missing address is the host's problem, got %v", err)
	}
}
