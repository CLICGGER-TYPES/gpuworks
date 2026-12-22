package messages

const (
	// ErrorSleepNotEnabled: a sleep order to a deployment that was not
	// created sleepable.
	ErrorSleepNotEnabled = "SLEEP_NOT_ENABLED"
	// ErrorSleepHostMemoryInsufficient: the node's host memory cannot hold the
	// weights an L1 sleep moves there.
	ErrorSleepHostMemoryInsufficient = "SLEEP_HOST_MEMORY_INSUFFICIENT"
	// ErrorSleepHostBackingInsufficient: a sleepable deployment on {vendor}
	// keeps host memory behind the GPU memory its engine takes, and {node}
	// has {available_gib} GiB available where {need_gib} GiB is needed.
	ErrorSleepHostBackingInsufficient = "SLEEP_HOST_BACKING_INSUFFICIENT"
	// ErrorSleepMemoryLimitInsufficient: an instance on {node} runs under a
	// container memory limit of {limit_gib} GiB, and an L1 sleep would hold
	// {need_gib} GiB in it (the weights it moves into host memory, the CPU
	// KV tier the engine already holds and the engine process's own memory),
	// ADR 0121.
	ErrorSleepMemoryLimitInsufficient = "SLEEP_MEMORY_LIMIT_INSUFFICIENT"
	// ErrorSleepL2ImageUnsupported: runner {image} has a known L2 weight
	// reload failure. The platform refuses the order before discarding weights.
	ErrorSleepL2ImageUnsupported = "SLEEP_L2_IMAGE_UNSUPPORTED"
	// ErrorSleepWakeInFlight: a sleep ordered for {instances} while their
	// wake has not landed, their engines still reporting the sleep they are
	// waking from; {waited_sec} is how long ago the wake was ordered, absent
	// when the timeline does not say, and {limit_sec} how long a wake has to
	// land before it counts as failed and holds the sleep back no longer.
	// Sent now, the sleep would read as landed on that report and free cards
	// the engine is taking back (ADR 0059, 2026-12-09 amendment, decision
	// 8); try again once the wake lands. An order of several replicas holds
	// only those back (planning.SleepOrdered.HeldBack).
	ErrorSleepWakeInFlight = "SLEEP_WAKE_IN_FLIGHT"
	// ErrorSleepTermNotReady: a regained cluster leader's controller has not
	// yet started its new leadership term and cleared wake sightings, so a
	// sleep or yielding-wake order was refused before any write (503, retryable).
	ErrorSleepTermNotReady = "SLEEP_TERM_NOT_READY"
	// ErrorWakeInsufficientGPUMemory: the GPUs {gpu_indexes} on {node} cannot
	// take a sleeping instance back, {shortfall_gib} GiB short; {held_by}
	// says what keeps the memory and {refused} lists every refusal of the
	// wake.
	ErrorWakeInsufficientGPUMemory = "WAKE_INSUFFICIENT_GPU_MEMORY"
	// ErrorWakeGPUHeldOutside: a process outside the platform holds the GPUs
	// {gpu_indexes} on {node} a sleeping instance needs back.
	ErrorWakeGPUHeldOutside = "WAKE_GPU_HELD_OUTSIDE"
)

// SleepRefusalFallback is the English wire text for a refused sleep order or
// sleep declaration; the UI renders the code.
func SleepRefusalFallback(code string) string {
	switch code {
	case ErrorSleepNotEnabled:
		return "sleep mode was not enabled for this deployment"
	case ErrorSleepEngineUnsupported:
		return "the deployment's engine does not support sleep mode"
	case ErrorInstanceNotServing:
		return "the instance fills no replica: it failed, is draining or is being removed"
	case ErrorSleepRoleCannotEmpty:
		return "the role cannot be left without an awake instance; sleep the whole deployment instead"
	case ErrorSleepHostMemoryInsufficient:
		return "the node's host memory cannot hold the weights an L1 sleep moves there; sleep at L2 instead"
	case ErrorSleepMemoryLimitInsufficient:
		return "the container's memory limit cannot hold the weights an L1 sleep moves into the engine's host memory; sleep at L2 instead, or raise the limit"
	case ErrorSleepL2ImageUnsupported:
		return "this runner image cannot reliably reload weights after L2 sleep; use L1 or an image verified for L2"
	case ErrorSleepWakeInFlight:
		return "the instances are still waking: their wake has not landed yet; try again once they are awake"
	case ErrorSleepTermNotReady:
		return "leader failover is still finishing; try again in a moment"
	case ErrorSleepHostBackingInsufficient:
		return "the node's host memory cannot back the GPU memory a sleepable engine takes on this accelerator; lower gpu_memory_utilization or turn sleep off"
	case ErrorPDNotPD:
		return "deployment is not PD disaggregated"
	case ErrorPDRoleUnknown:
		return "the role is not a role of this deployment"
	case ErrorAcceleratorFeatureUnsupported:
		return "the selected accelerator does not support sleep mode"
	}
	return "sleep order refused"
}
