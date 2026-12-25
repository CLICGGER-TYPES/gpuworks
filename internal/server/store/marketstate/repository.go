package marketstate

// RepositoryChange commits the selected source and a verified offline
// catalog together. With no material it only switches sources.
type RepositoryChange struct {
	Previous, Next string
	HubID          string
	Seen, Material []Stream
	Pins           []Binding
}
