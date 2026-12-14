package messages

// Steps of install and upgrade that did not do their work.
const (
	// ErrorPrivilegedStepUnconfirmed: the privileged step {step} of an
	// install or upgrade exited 0 without printing its closing line, so its
	// script did not run as given and wrote nothing. A sudo that rewrites
	// its arguments does this: the gcc-toolset wrapper empties every
	// argument that contains a single quote and so runs an empty script.
	// The command stopped there.
	ErrorPrivilegedStepUnconfirmed = "PRIVILEGED_STEP_UNCONFIRMED"
)

// InstallationStepCodes lists the installation step codes, for the check
// that clients carry text for each.
func InstallationStepCodes() []string {
	return []string{ErrorPrivilegedStepUnconfirmed}
}
