// Package officialspec checks one signed channel selection independently
// of the requester's manifest. It never modifies the server catalog.
package officialspec

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/pkg/catalogasset"
)

const Purpose = "official-spec-v1"

// Request is the release approved by the signer. No file hashes, risk
// annotations, publisher or plan identity are taken from the platform.
type Request struct {
	Channel, ChannelVersion, Model, Spec, Hub, ReleaseID, Version string
}

type Binding struct {
	Channel        string `json:"channel"`
	ChannelVersion string `json:"channel_version"`
	PackageDigest  string `json:"package_digest"`
	PublisherID    string `json:"publisher_id"`
	PlanID         string `json:"plan_id"`
	ReleaseID      string `json:"release_id"`
	Version        string `json:"version"`
	Model          string `json:"model_key"`
	Spec           string `json:"spec_name"`
	ConfigSHA      string `json:"config_sha"`
	ManifestSHA    string `json:"manifest_sha"`
}

type Proof struct {
	KeyID     string `json:"key_id"`
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

func hash(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func readFile(dir fs.FS, name string, limit int64) ([]byte, error) {
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return b, nil
}

// derive only admits the exact catalog named by a trusted, edition-matched
// index. Version is an opaque equality check, never a lexical comparison.
func derive(dir fs.FS, req Request, trusted distribution.Keys) (Binding, []byte, error) {
	var empty Binding
	if !distribution.KnownChannel(req.Channel) || req.ChannelVersion == "" || req.Model == "" || req.Spec == "" ||
		!identifier.MatchString(req.Hub) || !identifier.MatchString(req.ReleaseID) || !identifier.MatchString(req.Version) {
		return empty, nil, errors.New("incomplete official release selection")
	}
	raw, err := readFile(dir, req.Channel+".json", 4<<20)
	if err != nil {
		return empty, nil, err
	}
	payload, _, err := distribution.Open(raw, trusted)
	if err != nil {
		return empty, nil, err
	}
	index, err := distribution.ParseIndex(payload, req.Channel)
	if err != nil {
		return empty, nil, err
	}
	pub := index.TemplateCatalog
	if pub == nil || pub.Version != req.ChannelVersion || pub.Size > catalogasset.MaxPackageBytes {
		return empty, nil, errors.New("signed template catalog version or size mismatch")
	}
	data, err := readFile(dir, pub.SHA256+".tar.gz", pub.Size)
	if err != nil {
		return empty, nil, err
	}
	if int64(len(data)) != pub.Size || hash(data) != pub.SHA256 {
		return empty, nil, errors.New("signed archive mismatch")
	}
	a, err := ic.ReadPackageArchive(bytes.NewReader(data))
	if err != nil {
		return empty, nil, err
	}
	digest, err := ic.PackageDigest(a.FS)
	if err != nil || digest != pub.PackageDigest || pub.SchemaVersion != a.Package.Manifest.SchemaVersion {
		return empty, nil, errors.New("native package digest or schema mismatch")
	}
	doc, _, err := a.SelectSpec(req.Model, req.Spec)
	if err != nil {
		return empty, nil, err
	}
	// SelectSpec rebuilds a normalized package. Only the signed source
	// retains the exact declarations used by the publisher.
	manifest, err := project(req, doc, a.FS)
	if err != nil {
		return empty, nil, err
	}
	b, err := json.Marshal(manifest)
	if err != nil {
		return empty, nil, err
	}
	return Binding{Channel: req.Channel, ChannelVersion: pub.Version, PackageDigest: digest,
		PublisherID: manifest.PublisherID, PlanID: manifest.PlanID, ReleaseID: req.ReleaseID, Version: req.Version,
		Model: req.Model, Spec: req.Spec, ConfigSHA: manifest.ConfigSHA, ManifestSHA: "sha256:" + hash(b)}, b, nil
}

// The native reader fills in asset sizes and canonicalizes PD mode IDs.
// Reproduce the authenticated spelling for hashing, leaving runtime values intact.
func declaredModel(m ic.InferenceModel, tree fs.FS) (ic.InferenceModel, error) {
	spec := m.Specs[0]
	if len(spec.Assets) == 0 && spec.PDMode == "" {
		return m, nil
	}
	declared, err := readModel(tree, m.ModelID)
	if err != nil {
		return m, err
	}
	for _, original := range declared.Specs {
		if original.Name != spec.Name {
			continue
		}
		mode := strings.TrimSpace(original.PDMode)
		if pdmode.CanonicalName(mode) != spec.PDMode {
			return m, errors.New("unexpected PD mode declaration")
		}
		spec.PDMode = mode
		if len(original.Assets) != len(spec.Assets) {
			return m, errors.New("unexpected asset count")
		}
		spec.Assets = slices.Clone(spec.Assets)
		for i, a := range original.Assets {
			got := &spec.Assets[i]
			if a.File != got.File || a.SHA256 != got.SHA256 || (a.SizeBytes != 0 && a.SizeBytes != got.SizeBytes) {
				return m, errors.New("unexpected asset declaration")
			}
			got.SizeBytes = a.SizeBytes
		}
		m.Specs = []ic.InferenceSpec{spec}
		return m, nil
	}
	return m, errors.New("missing spec declaration")
}

func readModel(tree fs.FS, id string) (ic.InferenceModel, error) {
	var model ic.InferenceModel
	data, err := fs.ReadFile(tree, "models/"+id+"/model.yaml")
	if errors.Is(err, fs.ErrNotExist) {
		// Single-file artifacts contain a flat catalog at the root.
		raw, err := fs.ReadFile(tree, "model.yaml")
		if err != nil {
			return model, err
		}
		doc, err := ic.DecodeYAML(raw)
		if err != nil || len(doc.Models) != 1 || len(doc.Models[0].Specs) != 1 {
			return model, errors.New("invalid flat declaration")
		}
		model = doc.Models[0]
	} else if err != nil {
		return model, err
	} else {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&model); err != nil {
			return model, err
		}
	}
	if model.ModelID != id {
		return model, errors.New("unexpected model declaration")
	}
	return model, nil
}

func message(keyID string, raw []byte) []byte {
	var buf []byte
	for _, field := range [][]byte{[]byte(Purpose), []byte(keyID), raw} {
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(field)))
		buf = append(buf, field...)
	}
	return buf
}

// Sign reads a local mirror and uses the built-in channel keys. Comparing
// bytes also excludes duplicate JSON keys, extra files and omitted risks.
func Sign(dir fs.FS, req Request, manifest []byte, keyID string, key ed25519.PrivateKey) (Proof, error) {
	return sign(dir, req, manifest, keyID, key, distribution.TrustedKeys())
}

func sign(dir fs.FS, req Request, manifest []byte, keyID string, key ed25519.PrivateKey, trusted distribution.Keys) (Proof, error) {
	if !identifier.MatchString(keyID) || len(key) != ed25519.PrivateKeySize || trusted[keyID] != nil {
		return Proof{}, errors.New("expected a dedicated official spec key")
	}
	for _, pub := range trusted {
		if bytes.Equal(pub, key.Public().(ed25519.PublicKey)) {
			return Proof{}, errors.New("channel key cannot sign spec proofs")
		}
	}
	binding, want, err := derive(dir, req, trusted)
	if err != nil {
		return Proof{}, err
	}
	if !bytes.Equal(want, manifest) {
		return Proof{}, errors.New("manifest differs from signed channel selection")
	}
	raw, err := json.Marshal(binding)
	if err != nil {
		return Proof{}, err
	}
	enc := base64.RawURLEncoding
	return Proof{KeyID: keyID, Payload: enc.EncodeToString(raw), Signature: enc.EncodeToString(ed25519.Sign(key, message(keyID, raw)))}, nil
}

// Verify takes only active, purpose-specific public keys and an independently
// expected binding. Verify the received bytes before comparing canonical form.
func Verify(p Proof, want Binding, keys distribution.Keys) error {
	key := keys[p.KeyID]
	if !identifier.MatchString(p.KeyID) || len(key) != ed25519.PublicKeySize || len(p.Payload) > 16384 || len(p.Signature) != 86 {
		return distribution.ErrUntrusted
	}
	enc := base64.RawURLEncoding.Strict()
	raw, err := enc.DecodeString(p.Payload)
	if err != nil || enc.EncodeToString(raw) != p.Payload {
		return distribution.ErrUntrusted
	}
	sig, err := enc.DecodeString(p.Signature)
	if err != nil || !ed25519.Verify(key, message(p.KeyID, raw), sig) {
		return distribution.ErrUntrusted
	}
	expected, err := json.Marshal(want)
	if err != nil || !bytes.Equal(raw, expected) {
		return distribution.ErrUntrusted
	}
	return nil
}
