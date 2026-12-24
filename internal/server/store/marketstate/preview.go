package marketstate

import "errors"

var ErrConflict = errors.New("community release identity or revision changed")

// CommunityCurrent is a read projection of a managed pointer. The label and
// version belong to the release, never to the shared model or another author.
type CommunityCurrent struct {
	TemplateID                                                                   uint
	LocalSpecName                                                                string
	CopyID, HubID, PlanID, PublisherID, PublisherKind                            string
	Revision                                                                     int64
	ReleaseID, Version, ModelKey, OriginalSpecName, ManifestSHA, ReceivedFileSHA string
}

// CommunityComparison reads the current pointer and its exact spec together.
// A preview checks existing pins but must not create even a digest row.
type CommunityComparison struct {
	CommunityCurrent
	Image, ImageSources, Engine, Quantization, WeightSources, Placement, Assets    string
	GPUs                                                                           string `gorm:"column:gpus"`
	Args, Env, Entrypoint, PreStartArgv, PreStartScript, DockerArgs, ManualCommand string
}
