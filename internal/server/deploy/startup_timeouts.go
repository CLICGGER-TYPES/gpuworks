package deploy

import "slices"

// AutoTimeoutFlagsKey is persisted with the launch and never set by clients.
const AutoTimeoutFlagsKey = "_auto_timeout_flags"

// Replacing the image may remove support, but editing an existing deployment
// must never add a default that was absent at creation.
func (q *LaunchConfig) restrictTimeouts(supported []string) {
	q.AutoTimeoutFlags = slices.DeleteFunc(q.AutoTimeoutFlags, func(flag string) bool {
		return !slices.Contains(supported, flag)
	})
}

// extendedTimeoutSeconds leaves an unknown or longer native timeout implicit.
// Each engine owns the spelling and placement of its flags.
func extendedTimeoutSeconds(budget, native int) (int, bool) {
	if native <= 0 || budget <= native {
		return 0, false
	}
	return budget, true
}
