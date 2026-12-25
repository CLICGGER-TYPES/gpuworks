package api

import (
	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// instanceRuntimeFailure is the instance's structured failure reason as a
// product message the client renders in its locale; nil for a row without
// one (an older agent's report or an older row), whose Message is all there
// is. dep looks up the instance's deployment (nil: none to look up); it is
// called only for an engine that refused its arguments, whose cause then
// names the image the template's arguments were validated on when the
// deployment runs another one (deployment.ArgsRefusedOffTemplateImage).
func instanceRuntimeFailure(in *store.Instance, dep func() *store.Deployment) *dto.ProductMessage {
	failure := in.Failure()
	if failure == nil {
		return nil
	}
	out := runtimeFailureMessage(*failure, in.Message, oomLimit(*failure, in.MemoryLimit))
	if index, image := deployment.ArgsRefusedOffTemplateImage(*failure, dep); image != "" {
		out.Params["causes"].([]dto.ProductMessage)[index].Params["template_image"] = image
	}
	return out
}

// oomLimit is the memory limit a kill for memory happened at (ADR 0121
// decision 4): the limit in the instance's launch snapshot, the value its
// container was started with. 0 for any other failure, read only for a kill.
func oomLimit(failure proto.RuntimeFailure, limit func() int64) int64 {
	if failure.Code != proto.ErrorContainerOOMKilled {
		return 0
	}
	return limit()
}

// runtimeFailureMessage maps a runtime failure to a product message: the
// code, its typed fields as params, message as the English fallback (the
// code itself when there is none). The params map exists only here, at the
// API boundary (ADR 0032). memoryLimit is the limit a kill for memory
// happened at, sent as memory_limit_bytes when there was one.
func runtimeFailureMessage(failure proto.RuntimeFailure, message string, memoryLimit int64) *dto.ProductMessage {
	if message == "" {
		message = failure.Code
	}
	brand := accelerator.VendorBrand(failure.Vendor)
	if brand == "" {
		brand = failure.Vendor
	}
	params := map[string]any{
		"vendor": brand, "os": failure.OS, "arch": failure.Arch, "runtime": failure.Runtime,
		"required_os": failure.RequiredOS, "required_arch": failure.RequiredArch, "required_runtime": failure.RequiredRuntime,
		"resource": failure.Resource, "feature": failure.Feature, "phase": failure.Phase,
		"detail": failure.Detail, "node": failure.Node,
	}
	if failure.ExitCode != nil {
		params["exit_code"] = *failure.ExitCode
	}
	if failure.OOMKilled {
		params["oom_killed"] = true
	}
	if memoryLimit > 0 {
		params["memory_limit_bytes"] = memoryLimit
	}
	if failure.Port != 0 {
		params["port"] = failure.Port
	}
	if failure.Rank != nil {
		params["rank"] = *failure.Rank
	}
	if len(failure.Evidence) > 0 {
		params["evidence"] = failure.Evidence
	}
	if len(failure.Peers) > 0 {
		// The other ranks' last lines (ADR 0057, 2026-12-02 revision), in
		// proto.PeerOutput's own wire keys.
		params["peers"] = failure.Peers
	}
	if len(failure.Causes) > 0 {
		causes := make([]dto.ProductMessage, len(failure.Causes))
		for i, c := range failure.Causes {
			causes[i] = failureCauseMessage(c)
		}
		params["causes"] = causes
	}
	return &dto.ProductMessage{Code: failure.Code, Params: params, Message: message}
}

// failureCauseMessage maps one known engine failure the output showed.
func failureCauseMessage(c proto.FailureCause) dto.ProductMessage {
	params := map[string]any{}
	if c.NativeCode != "" {
		params["native_code"] = c.NativeCode
	}
	if c.GLIBC != "" {
		params["glibc"] = c.GLIBC
	}
	// A dGPU memory limit: the device and what the engine would have held
	// are there when the output named them.
	if c.RequestedBytes > 0 {
		params["requested_bytes"] = c.RequestedBytes
	}
	if c.Device != nil {
		params["device"] = *c.Device
	}
	if c.Device != nil || c.NeededBytes > 0 {
		params["needed_bytes"] = c.NeededBytes
	}
	if c.Device != nil || c.LimitBytes > 0 {
		params["limit_bytes"] = c.LimitBytes
	}
	if len(c.Evidence) > 0 {
		params["evidence"] = c.Evidence
	}
	return dto.ProductMessage{Code: c.Code, Params: params, Message: aihelper.CauseFallback(c)}
}

// eventRuntimeFailure replaces the structured reason an event stores (a
// failed transition's, or the failed attempt of a rebuild or give-up entry)
// with the product message the client renders; the event's English text
// stays its fallback: a transition's detail param, an attempt entry's reason.
// An event carries one of the two, never both, so the order does not choose
// between them. limits are the memory limits of the instances the events
// belong to (eventMemoryLimits), keyed by instance UUID.
func eventRuntimeFailure(params map[string]any, instance string, limits map[string]int64) {
	if _, ok := params["failure"]; !ok {
		return
	}
	failure := store.EventFailure(params)
	if failure == nil {
		delete(params, "failure")
		return
	}
	fallback, _ := params["detail"].(string)
	if fallback == "" {
		fallback, _ = params["reason"].(string)
	}
	params["failure"] = runtimeFailureMessage(*failure, fallback, oomLimit(*failure, func() int64 { return limits[instance] }))
}

// eventMemoryLimits reads the memory limit of each instance whose event
// reports a kill for memory, in one read of just those instances; none, and
// no read, when no event does. params[i] are evs[i]'s decoded params.
func (a *apiHandlers) eventMemoryLimits(t *store.TenantStore, evs []store.InstanceEvent, params []map[string]any) (map[string]int64, error) {
	var uuids []string
	for i, ev := range evs {
		if _, ok := params[i]["failure"]; !ok || ev.InstanceUUID == "" {
			continue
		}
		if failure := store.EventFailure(params[i]); failure != nil && failure.Code == proto.ErrorContainerOOMKilled {
			uuids = append(uuids, ev.InstanceUUID)
		}
	}
	if len(uuids) == 0 {
		return nil, nil
	}
	return t.InstanceMemoryLimits(uuids)
}
