package messages

// Container CPU and memory limit codes (ADR 0121).
const (
	// ErrorContainerLimitInvalid: a layer states {resource} as {value}, which
	// is neither 0 (inherit), -1 (no limit) nor a positive amount.
	ErrorContainerLimitInvalid = "CONTAINER_LIMIT_INVALID"
	// ErrorContainerMemoryLimitBelowLaunchNeed: the memory limit {limit_gib}
	// GiB is below the {need_gib} GiB the engine writes in full - the CPU KV
	// tier {tier_gib} GiB and the CPU offload {offload_gib} GiB - so the
	// container would be killed while it loads.
	ErrorContainerMemoryLimitBelowLaunchNeed = "CONTAINER_MEMORY_LIMIT_BELOW_LAUNCH_NEED"
)

// ContainerResourceErrorCodes lists the error codes above, for the copy test.
func ContainerResourceErrorCodes() []string {
	return []string{ErrorContainerLimitInvalid, ErrorContainerMemoryLimitBelowLaunchNeed}
}

// ContainerResourceWarningCodes lists the warning codes above.
func ContainerResourceWarningCodes() []string {
	return []string{WarningContainerMemoryLimitTight, WarningContainerCPULimitBelowEngineNeed}
}
