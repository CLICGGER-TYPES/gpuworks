package materialsync

import "gpuworks.ai/gpuworks/internal/server/memberdata"

// Facts is what a member found of one item on its own disk.
type Facts struct {
	// AtConsumer: a regular file of the item's length (when it is known) is
	// at the consumer path; for a catalog package, its directory is there.
	AtConsumer bool
	// InCopy: this member's canonical copy has a regular file named by the
	// key, of the item's length when it is known. Packages have none.
	InCopy bool
	// ConsumerDiffers: a settled regular file at the consumer path is known
	// to differ from the row's length or digest, so completion repairs it
	// once verified bytes are available locally or from a holder (ADR 0148
	// decision 8).
	ConsumerDiffers bool
}

// Step is what the completion does for one item.
type Step uint8

const (
	// StepNone: the member holds the item.
	StepNone Step = iota
	// StepKeepCopy: the consumer's file is copied into the canonical copy,
	// checked against the key, so other members can fetch it here.
	StepKeepCopy
	// StepInstall: the canonical copy is installed at the consumer path,
	// checked against the key.
	StepInstall
	// StepFetch: the bytes are fetched from a member that holds them,
	// checked against the key, and installed; for a package, the whole tree.
	StepFetch
	// StepRepair: the consumer path holds settled differing bytes; once
	// verified bytes are in hand (local canonical copy or fetched from a
	// holder), the bad consumer file is quarantined and replaced.
	StepRepair
)

func (s Step) String() string {
	switch s {
	case StepNone:
		return "none"
	case StepKeepCopy:
		return "keep_copy"
	case StepInstall:
		return "install"
	case StepFetch:
		return "fetch"
	case StepRepair:
		return "repair"
	}
	return "unknown"
}

// Plan answers the step that makes this member hold item, from what it found
// of it. A member fetches only what it has nowhere on its disk: bytes in its
// canonical copy are installed from there, so a member whose source stopped
// before it installed them still completes, and becomes a holder others find
// (ADR 0148 decision 4, GWKS-1105).
func Plan(item Item, f Facts) Step {
	if item.Class == memberdata.ClassCatalogPackage {
		if f.AtConsumer {
			return StepNone
		}
		return StepFetch
	}
	switch {
	case f.ConsumerDiffers:
		return StepRepair
	case f.AtConsumer && f.InCopy:
		return StepNone
	case f.AtConsumer:
		return StepKeepCopy
	case f.InCopy:
		return StepInstall
	default:
		return StepFetch
	}
}
