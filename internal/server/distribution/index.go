// Package distribution fetches what GPUWorks publishes — server releases, the
// system image catalog and the built-in inference template catalog — from a
// channel mirrored on several sources.
//
// Trust comes from the signed index, not from the source: every source is
// asked at once, the first index whose signature verifies wins, and every file
// is checked against the size and sha256 the index lists. A source is only
// transport, so a customer mirror or an offline copy is as good as the
// published ones (ADR 0040).
package distribution

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The channels GPUWorks publishes (ADR 0040): every master build goes to
// nightly, every v* tag to release.
const (
	ChannelNightly = "nightly"
	ChannelRelease = "release"
)

// Channels lists the published channels, nightly first.
var Channels = []string{ChannelNightly, ChannelRelease}

// KnownChannel reports whether name is one of the published channels.
func KnownChannel(name string) bool {
	for _, channel := range Channels {
		if name == channel {
			return true
		}
	}
	return false
}

// IndexSchema is the index layout this client understands. Fields added later
// are ignored; a change old clients must not misread bumps the schema.
const IndexSchema = 1

// Index is one channel's signed payload: what the channel currently offers.
type Index struct {
	Schema  int    `json:"schema"`
	Channel string `json:"channel"`
	// Edition is the edition the channel is published for; absent is
	// community. It is part of the signed payload, so a source cannot hand
	// one edition's release to another (ParseIndexFor).
	Edition         string          `json:"edition,omitempty"`
	PublishedAt     time.Time       `json:"published_at"`
	Server          ServerRelease   `json:"server"`
	PreviousServers []ServerRelease `json:"previous_servers,omitempty"`
	// ImageCatalog and TemplateCatalog are absent when a channel publishes no
	// catalog of that kind.
	// Each versioned entry is the fullest catalog its readers understand.
	// ImageCatalog is the legacy schema 3 channel entry.
	ImageCatalogV10 *CatalogFile     `json:"image_catalog_v10,omitempty"`
	ImageCatalogV9  *CatalogFile     `json:"image_catalog_v9,omitempty"`
	ImageCatalogV8  *CatalogFile     `json:"image_catalog_v8,omitempty"`
	ImageCatalogV7  *CatalogFile     `json:"image_catalog_v7,omitempty"`
	ImageCatalogV6  *CatalogFile     `json:"image_catalog_v6,omitempty"`
	ImageCatalogV5  *CatalogFile     `json:"image_catalog_v5,omitempty"`
	ImageCatalogV4  *CatalogFile     `json:"image_catalog_v4,omitempty"`
	ImageCatalog    *CatalogFile     `json:"image_catalog,omitempty"`
	TemplateCatalog *TemplateCatalog `json:"template_catalog,omitempty"`
}

// ServerRelease is the server build a channel offers, one archive per platform.
type ServerRelease struct {
	// DatabaseMigration is the highest core migration version of the build;
	// DatabaseMigrations is every one of them. The highest alone does not
	// say whether the build has a migration a database already records: a
	// migration merged out of numbering order sits below it. Indexes
	// published before DatabaseMigrations carry only the highest.
	DatabaseMigration  int           `json:"database_migration,omitempty"`
	DatabaseMigrations []int         `json:"database_migrations,omitempty"`
	ReleaseID          string        `json:"release_id"`
	Commit             string        `json:"commit"`
	BuiltAt            string        `json:"built_at"`
	Files              []ReleaseFile `json:"files"`
}

// File is one published file, addressed relative to a source's base URL.
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ReleaseFile is a server archive for one platform.
type ReleaseFile struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
	File
}

// CatalogFile is a published catalog. Version is for display and equality: it
// is never ordered (ADR 0040).
type CatalogFile struct {
	Version string `json:"version"`
	// CatalogDate is the source catalog's YYYY-MM-DD when this image
	// catalog last changed. Display only, never part of version comparison.
	CatalogDate string `json:"catalog_date,omitempty"`
	File
}

// TemplateCatalog is the published inference template catalog package.
// PackageDigest is the package's content identity (what the database records
// for its upstream specs); SHA256 covers the archive bytes.
type TemplateCatalog struct {
	CatalogFile
	PackageDigest string `json:"package_digest"`
	SchemaVersion int    `json:"schema_version"`
}

var (
	channelPattern   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	releaseIDPattern = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
	sha256Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidChannel reports whether name can be a channel.
func ValidChannel(name string) bool { return channelPattern.MatchString(name) }

// ParseIndex decodes and validates a verified payload for the channel that was
// asked for, as a community index (ParseIndexFor with no edition).
func ParseIndex(payload []byte, channel string) (Index, error) {
	return ParseIndexFor(payload, channel, "")
}

// ParseIndexFor decodes and validates a verified payload for the channel and
// edition that were asked for. A payload naming another channel is refused: a
// source must not be able to answer a release request with a nightly build.
// So is one naming another edition, which would replace a server with another
// edition's build; an empty edition on either side is community.
func ParseIndexFor(payload []byte, channel, edition string) (Index, error) {
	var index Index
	if err := json.Unmarshal(payload, &index); err != nil {
		return Index{}, fmt.Errorf("decode index: %w", err)
	}
	if err := index.Validate(); err != nil {
		return Index{}, err
	}
	if index.Channel != channel {
		return Index{}, fmt.Errorf("index is for channel %q, not %q", index.Channel, channel)
	}
	if !SameEdition(index.Edition, edition) {
		return Index{}, fmt.Errorf("index is for the %s edition, not %s", NormalizeEdition(index.Edition), NormalizeEdition(edition))
	}
	return index, nil
}

// CurrentImageCatalog prefers the newest catalog schema the channel publishes.
func (x Index) CurrentImageCatalog() *CatalogFile {
	if x.ImageCatalogV10 != nil {
		return x.ImageCatalogV10
	}
	if x.ImageCatalogV9 != nil {
		return x.ImageCatalogV9
	}
	if x.ImageCatalogV8 != nil {
		return x.ImageCatalogV8
	}
	if x.ImageCatalogV7 != nil {
		return x.ImageCatalogV7
	}
	if x.ImageCatalogV6 != nil {
		return x.ImageCatalogV6
	}
	if x.ImageCatalogV5 != nil {
		return x.ImageCatalogV5
	}
	if x.ImageCatalogV4 != nil {
		return x.ImageCatalogV4
	}
	return x.ImageCatalog
}

// Servers returns the signed choices in publication order, newest first.
func (x Index) Servers() []ServerRelease {
	return append([]ServerRelease{x.Server}, x.PreviousServers...)
}

func (x Index) FindServer(id string) (ServerRelease, bool) {
	if x.Server.ReleaseID == id {
		return x.Server, true
	}
	for _, release := range x.PreviousServers {
		if release.ReleaseID == id {
			return release, true
		}
	}
	return ServerRelease{}, false
}

// Validate checks the shape of an index: the schema, the channel, and that
// every file it names is a safe relative path with a size and a digest.
func (x Index) Validate() error {
	if x.Schema != IndexSchema {
		return fmt.Errorf("index schema %d is not supported (this build reads schema %d)", x.Schema, IndexSchema)
	}
	if !ValidChannel(x.Channel) {
		return fmt.Errorf("index channel %q is invalid", x.Channel)
	}
	if !ValidEdition(x.Edition) {
		return fmt.Errorf("index edition %q is invalid", x.Edition)
	}
	seen := make(map[string]bool)
	for _, release := range x.Servers() {
		if seen[release.ReleaseID] {
			return fmt.Errorf("duplicate server release %q", release.ReleaseID)
		}
		seen[release.ReleaseID] = true
		if err := release.validate(); err != nil {
			return err
		}
	}
	if x.ImageCatalogV10 != nil {
		if err := x.ImageCatalogV10.validate("image catalog v10"); err != nil {
			return err
		}
	}
	if x.ImageCatalogV9 != nil {
		if err := x.ImageCatalogV9.validate("image catalog v9"); err != nil {
			return err
		}
	}
	if x.ImageCatalogV8 != nil {
		if err := x.ImageCatalogV8.validate("image catalog v8"); err != nil {
			return err
		}
	}
	if x.ImageCatalogV7 != nil {
		if err := x.ImageCatalogV7.validate("image catalog v7"); err != nil {
			return err
		}
	}
	if x.ImageCatalogV6 != nil {
		if err := x.ImageCatalogV6.validate("image catalog v6"); err != nil {
			return err
		}
	}
	if x.ImageCatalogV5 != nil {
		if err := x.ImageCatalogV5.validate("image catalog v5"); err != nil {
			return err
		}
	}
	if x.ImageCatalogV4 != nil {
		if err := x.ImageCatalogV4.validate("image catalog v4"); err != nil {
			return err
		}
	}
	if x.ImageCatalog != nil {
		if err := x.ImageCatalog.validate("image catalog"); err != nil {
			return err
		}
	}
	if t := x.TemplateCatalog; t != nil {
		if err := t.CatalogFile.validate("template catalog"); err != nil {
			return err
		}
		if !sha256Pattern.MatchString(t.PackageDigest) {
			return fmt.Errorf("template catalog package_digest %q is not a sha256", t.PackageDigest)
		}
		if t.SchemaVersion <= 0 {
			return fmt.Errorf("template catalog schema_version must be positive")
		}
	}
	return nil
}

func (r ServerRelease) validate() error {
	if !releaseIDPattern.MatchString(r.ReleaseID) {
		return fmt.Errorf("index release_id %q is invalid", r.ReleaseID)
	}
	seen := make(map[string]bool, len(r.Files))
	for _, f := range r.Files {
		if f.OS == "" || f.Arch == "" {
			return fmt.Errorf("release file %s has no os/arch", f.Path)
		}
		key := f.OS + "/" + f.Arch
		if seen[key] {
			return fmt.Errorf("release lists %s twice", key)
		}
		seen[key] = true
		if err := f.File.validate(); err != nil {
			return fmt.Errorf("release file %s: %w", key, err)
		}
	}
	return nil
}

// DowngradesSchema reports whether a database that records the applied core
// migration versions has one this build does not: the build would open it
// on a schema it does not know (a cluster member refuses to start). With the
// build's full list every applied version is looked up, so a migration the
// build lacks below its highest counts as well; an index published before
// the list compares the highest versions only. Nothing applied, or a release
// that says nothing, does not downgrade.
func (r ServerRelease) DowngradesSchema(applied []int) bool {
	if len(applied) == 0 {
		return false
	}
	if len(r.DatabaseMigrations) > 0 {
		for _, version := range applied {
			if !slices.Contains(r.DatabaseMigrations, version) {
				return true
			}
		}
		return false
	}
	return r.DatabaseMigration > 0 && r.DatabaseMigration < slices.Max(applied)
}

func (c CatalogFile) validate(what string) error {
	if strings.TrimSpace(c.Version) == "" {
		return fmt.Errorf("%s has no version", what)
	}
	if err := c.File.validate(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// validate refuses anything a client could be steered by: absolute paths,
// parent references, URLs or backslashes in the path, and a file without a
// size or a full digest.
func (f File) validate() error {
	p := f.Path
	switch {
	case p == "", strings.HasPrefix(p, "/"), strings.Contains(p, "\\"), strings.Contains(p, "://"),
		path.Clean(p) != p, p == "..", strings.HasPrefix(p, "../"):
		return fmt.Errorf("path %q is not a plain relative path", p)
	case f.Size <= 0:
		return fmt.Errorf("%s has no size", p)
	case !sha256Pattern.MatchString(f.SHA256):
		return fmt.Errorf("%s sha256 %q is not 64 lowercase hex digits", p, f.SHA256)
	}
	return nil
}

// NewerThan reports whether this release is an update for a server running
// releaseID built at builtAt: a different release that orders after it (see
// compareBuilds). Moving from a nightly build to the release channel must not
// offer the older release as an update. When the two cannot be ordered (a
// local build) any other release counts as newer.
func (r ServerRelease) NewerThan(releaseID, builtAt string) bool {
	if r.ReleaseID == releaseID {
		return false
	}
	order, ok := compareBuilds(r.ReleaseID, r.BuiltAt, releaseID, builtAt)
	return !ok || order > 0
}

// OlderThan reports whether this release orders before a server running
// releaseID built at builtAt (see compareBuilds). The catalogs a channel
// publishes come from its release's build, so a channel whose release is
// older than the running server offers catalogs no newer than the ones that
// server embeds. When the two cannot be ordered (a local build) nothing is
// known to be older.
func (r ServerRelease) OlderThan(releaseID, builtAt string) bool {
	order, ok := compareBuilds(r.ReleaseID, r.BuiltAt, releaseID, builtAt)
	return ok && order < 0
}

// Unpublished reports whether a server built for this channel (its build
// channel, release id and build time) is later than the channel's newest
// release without being one of the releases the channel lists: a build from
// a branch or a working tree. Build time does not place such a build against
// the channel's releases, since it can lack what an earlier-built release
// has, so it is neither up to date nor ahead. A build of another channel and
// two version tags keep the order compareBuilds gives them.
func (x Index) Unpublished(buildChannel, releaseID, builtAt string) bool {
	if buildChannel != x.Channel || !x.Server.OlderThan(releaseID, builtAt) {
		return false
	}
	if IsReleaseVersion(releaseID) && IsReleaseVersion(x.Server.ReleaseID) {
		return false
	}
	_, listed := x.FindServer(releaseID)
	return !listed
}

// VersionChange classifies a replacement using only the two reported IDs.
func VersionChange(current, target string) string {
	if current == target {
		return ""
	}
	order, known := compareBuilds(target, "", current, "")
	switch {
	case known && order > 0:
		return "upgrade"
	case known && order < 0:
		return "downgrade"
	default:
		return "different_build"
	}
}

// compareBuilds orders two builds. Two version tags (vYY.M.PATCH, see
// docs/dev/release.md#版本号) order by version, so a patch to an older
// release line built after a newer line is still older. Anything else, such
// as a nightly's short commit, orders by build time. ok is false when the
// times cannot be read.
func compareBuilds(theirID, theirBuilt, ourID, ourBuilt string) (order int, ok bool) {
	if theirs, ok := parseReleaseVersion(theirID); ok {
		if ours, ok := parseReleaseVersion(ourID); ok {
			return slices.Compare(theirs[:], ours[:]), true
		}
	}
	theirTime, err := time.Parse(time.RFC3339, strings.TrimSpace(theirBuilt))
	if err != nil {
		return 0, false
	}
	ourTime, err := time.Parse(time.RFC3339, strings.TrimSpace(ourBuilt))
	if err != nil {
		return 0, false
	}
	return theirTime.Compare(ourTime), true
}

var releaseVersionPattern = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)$`)

// IsReleaseVersion reports whether id is a release tag vYY.M.PATCH, as the
// release channel publishes, rather than a nightly build's short commit.
func IsReleaseVersion(id string) bool {
	_, ok := parseReleaseVersion(id)
	return ok
}

// parseReleaseVersion reads a release tag vYY.M.PATCH. A pre-release or a
// git describe suffix is not a release version.
func parseReleaseVersion(id string) ([3]int, bool) {
	m := releaseVersionPattern.FindStringSubmatch(id)
	if m == nil {
		return [3]int{}, false
	}
	var v [3]int
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return [3]int{}, false
		}
		v[i] = n
	}
	return v, true
}

// Asset picks the server archive for a platform.
func (r ServerRelease) Asset(goos, goarch string) (ReleaseFile, error) {
	for _, f := range r.Files {
		if f.OS == goos && f.Arch == goarch {
			return f, nil
		}
	}
	return ReleaseFile{}, fmt.Errorf("release %s has no %s/%s build", r.ReleaseID, goos, goarch)
}
