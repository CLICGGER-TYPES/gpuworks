package proto

// IsContainerID reports whether value is an immutable container runtime ID:
// 12 to 64 hexadecimal characters, as docker, nerdctl and containerd report
// one in full or abbreviated. A container name (the agent's deterministic
// gpuworks-<uuid> one among them) is not: it names whichever container holds
// it at the time.
func IsContainerID(value string) bool {
	if len(value) < 12 || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}
