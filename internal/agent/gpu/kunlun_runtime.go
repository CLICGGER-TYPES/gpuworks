package gpu

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// XDR is the only transport device owned by this backend. Verbs devices,
// rails and resource limits belong to the server's network resolution.
// Reuse the native device inspector so tests and production both use Lstat.
func (p *KunlunProber) verifyKunlunXDR() error {
	info, err := p.inspect(accelerator.KunlunXDRDevice)
	if err != nil {
		return fmt.Errorf("Kunlun multi-node runtime requires XDR: %w", err)
	}
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 || mode&os.ModeDevice == 0 || mode&os.ModeCharDevice == 0 {
		return fmt.Errorf("Kunlun multi-node runtime requires XDR: %s is not a real character device", accelerator.KunlunXDRDevice)
	}
	return nil
}

var _ CrossHostDeviceProber = (*KunlunProber)(nil)

// CrossHostDevices reports the device check used again at launch.
func (p *KunlunProber) CrossHostDevices() map[string]bool {
	return map[string]bool{accelerator.KunlunXDRDevice: p.verifyKunlunXDR() == nil}
}

// Check the effective container resources, not the identity of the selected
// network. Docker arguments alone cannot establish how that network was chosen.
func kunlunResourceError(resource, reason string) *InjectionError {
	return &InjectionError{Failure: proto.RuntimeFailure{Code: proto.ErrorAcceleratorResourceUnavailable, Vendor: accelerator.VendorKunlunxin, Resource: resource}, Reason: reason}
}

func resolvedKunlunRDMAArgs(args []string) *InjectionError {
	own := runtime.ParseOwnOptions(args)
	hasMemlock := false
	for _, limit := range own.Ulimits {
		if !strings.HasPrefix(limit, "memlock=") {
			continue
		}
		hasMemlock = true
		if limit != "memlock=-1" && limit != "memlock=-1:-1" {
			return kunlunResourceError("memlock", "Kunlun host RDMA requires unlimited memlock; resolved limit is finite")
		}
	}
	rdma := runtime.Device{Path: "/dev/infiniband"}
	mapped := runtime.Device{Path: "/dev/infiniband", Access: runtime.DeviceAccessAll}
	if !slices.ContainsFunc(own.Devices, func(value string) bool {
		return value == rdma.DockerValue() || value == mapped.DockerValue() || value == "/dev/infiniband:/dev/infiniband"
	}) {
		return kunlunResourceError("/dev/infiniband", "Kunlun multi-node runtime requires resolved host RDMA device access")
	}
	if !slices.ContainsFunc(own.Capabilities, func(value string) bool { return strings.EqualFold(value, "IPC_LOCK") }) {
		return kunlunResourceError("IPC_LOCK", "Kunlun host RDMA requires IPC_LOCK capability")
	}
	if !hasMemlock {
		return kunlunResourceError("memlock", "Kunlun host RDMA requires an explicit unlimited memlock limit")
	}
	return nil
}

var _ TopologyAwareInjector = (*KunlunProber)(nil)

func (p *KunlunProber) RuntimeInjectionForLaunch(ctx context.Context, req InjectionRequest) RuntimeInjection {
	if len(req.Indexes) == 0 {
		return RuntimeInjection{}
	}
	inj := p.runtimeInjectionForDriver(ctx, req.Indexes, req.Runtime.Name)
	if inj.UnsupportedReason != "" {
		return inj
	}
	if !accelerator.RequiresCollectiveInterface(p.Vendor(), req.NNodes, len(req.Indexes)) {
		return inj
	}
	if req.NNodes > 1 {
		if err := resolvedKunlunRDMAArgs(req.DockerArgs); err != nil {
			return rejectedInjection(err.Failure, err.Error())
		}
		if strings.TrimSpace(req.Env[accelerator.KunlunRDMANICsEnv]) == "" {
			err := kunlunResourceError(accelerator.KunlunRDMANICsEnv, "set BKCL_RDMA_NICS to the verified RDMA netdev list for this node")
			return rejectedInjection(err.Failure, err.Error())
		}
	}
	glooInterface := strings.TrimSpace(req.Env["GLOO_SOCKET_IFNAME"])
	if glooInterface == "" || glooInterface == "lo" {
		reason := "Kunlun multi-GPU inference requires a selected compute network"
		if req.NNodes > 1 {
			reason = "Kunlun multi-node inference requires a selected compute network"
		}
		err := kunlunResourceError("GLOO_SOCKET_IFNAME", reason)
		return rejectedInjection(err.Failure, err.Error())
	}
	if req.NNodes > 1 {
		if err := p.verifyKunlunXDR(); err != nil {
			return rejectedInjection(proto.RuntimeFailure{Code: proto.ErrorAcceleratorResourceUnavailable, Vendor: p.Vendor(), Resource: accelerator.KunlunXDRDevice}, err.Error())
		}
		inj.Grant.Devices = append(inj.Grant.Devices, runtime.Device{Path: accelerator.KunlunXDRDevice})
		inj.Grant.Replaces.Devices = append(inj.Grant.Replaces.Devices, accelerator.KunlunXDRDevice)
	}
	if err := ctx.Err(); err != nil {
		return rejectedInjection(proto.RuntimeFailure{Code: proto.ErrorAcceleratorDeviceUnavailable, Vendor: p.Vendor()}, err.Error())
	}
	selection := inj.Env
	inj.Env = make(map[string]string, len(selection)+4)
	for key, value := range selection {
		inj.Env[key] = value
	}
	if req.NNodes > 1 {
		inj.Env["BKCL_ENABLE_XDR"] = "1"
		inj.Env["BKCL_RDMA_VERBS"] = "1"
		inj.Env["BKCL_ENABLE_IBGDA"] = "0"
	}
	inj.Env["BKCL_SOCKET_IFNAME"] = glooInterface
	return inj
}
