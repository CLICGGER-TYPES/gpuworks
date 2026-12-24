// Package marketplace verifies single-spec releases and maintains a local
// signed catalog. It does not install models, execute scripts or start workloads.
package marketplace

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
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
)

const (
	keysPurpose       = "flitai-keys-v1"
	indexPurpose      = "flitai-index-v1"
	revocationPurpose = "flitai-revocations-v1"
	releasePurpose    = "flitai-release-v1"
	detailPurpose     = "flitai-detail-v1"
)

var (
	ErrHub         = errors.New("unknown or invalid marketplace hub")
	ErrOffline     = errors.New("marketplace networking disabled")
	ErrUntrusted   = errors.New("untrusted marketplace signature or key")
	ErrExpired     = errors.New("expired marketplace material")
	ErrInvalid     = errors.New("invalid marketplace document")
	ErrArtifact    = errors.New("invalid marketplace file")
	ErrMismatch    = errors.New("marketplace release differs from signed material")
	ErrRevoked     = errors.New("marketplace release revoked")
	ErrRollback    = errors.New("marketplace stream rollback or fork")
	ErrUnavailable = errors.New("marketplace material unavailable")
	idPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	hexDigest      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	b64            = base64.RawURLEncoding.Strict()
)

func digest(raw []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) }
func validDigest(s string) bool {
	return strings.HasPrefix(s, "sha256:") && hexDigest.MatchString(s[7:])
}

func decode64(s string) ([]byte, error) {
	raw, err := b64.DecodeString(s)
	if err != nil || len(raw) == 0 || b64.EncodeToString(raw) != s {
		return nil, ErrInvalid
	}
	return raw, nil
}

// encoding/json ordinarily accepts duplicate names and case-insensitive
// matches. All protocol field names are lower case. Inspect decoded names,
// including escaped spellings, before decoding into typed structs.
func strictJSON(raw []byte, out any) error {
	return decodeDocument(raw, out)
}

// Nullable fields apply only to the outer object. Signed documents always use
// strictJSON, which rejects null at every depth.
func decodeDocument(raw []byte, out any, nullable ...string) error {
	if !utf8.Valid(raw) {
		return ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := scanJSON(dec, 0, "", nullable); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return ErrInvalid
	}
	dec = json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(out) != nil {
		return ErrInvalid
	}
	return nil
}

func scanJSON(dec *json.Decoder, depth int, field string, nullable []string) error {
	if depth > 16 {
		return ErrInvalid
	}
	v, err := dec.Token()
	if err != nil || v == nil && !(depth == 1 && slices.Contains(nullable, field)) {
		return ErrInvalid
	}
	start, container := v.(json.Delim)
	if !container {
		return nil
	}
	seen := map[string]bool{}
	for dec.More() {
		var key string
		if start == '{' {
			k, err := dec.Token()
			name, ok := k.(string)
			if err != nil || !ok || name == "" || seen[name] || name != strings.ToLower(name) {
				return ErrInvalid
			}
			seen[name] = true
			key = name
		}
		if err := scanJSON(dec, depth+1, key, nullable); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return ErrInvalid
	}
	return nil
}

type envelope struct {
	KeyID     string              `json:"key_id"`
	Payload   string              `json:"payload"`
	Signature string              `json:"signature"`
	Official  *officialspec.Proof `json:"official_proof,omitempty"`
}

func open(raw []byte, purpose string, keys distribution.Keys) (envelope, []byte, error) {
	var env envelope
	if strictJSON(raw, &env) != nil || env.Official != nil && purpose != releasePurpose {
		return envelope{}, nil, ErrInvalid
	}
	key := keys[env.KeyID]
	if !idPattern.MatchString(env.KeyID) || len(key) != ed25519.PublicKeySize || len(env.Signature) != 86 {
		return envelope{}, nil, ErrUntrusted
	}
	payload, err := decode64(env.Payload)
	if err != nil || !utf8.Valid(payload) {
		return envelope{}, nil, ErrInvalid
	}
	sig, err := decode64(env.Signature)
	if err != nil {
		return envelope{}, nil, ErrUntrusted
	}
	// Authenticate the original bytes. Never build the signature input
	// from decoded claims or re-encoded JSON.
	msg := make([]byte, 0, len(payload)+len(purpose)+len(env.KeyID)+12)
	for _, part := range [][]byte{[]byte(purpose), []byte(env.KeyID), payload} {
		msg = binary.BigEndian.AppendUint32(msg, uint32(len(part)))
		msg = append(msg, part...)
	}
	if !ed25519.Verify(key, msg, sig) {
		return envelope{}, nil, ErrUntrusted
	}
	return env, payload, nil
}

func verifyOfficial(proof *officialspec.Proof, m officialspec.Manifest, sha string, keys distribution.Keys) error {
	if m.Source == "community" {
		if proof != nil {
			return ErrUntrusted
		}
		return nil
	}
	if proof == nil || m.Source != "official" || m.PublisherID != "pub-official" {
		return ErrUntrusted
	}
	raw, err := decode64(proof.Payload)
	var binding officialspec.Binding
	if err != nil || strictJSON(raw, &binding) != nil || !distribution.KnownChannel(binding.Channel) ||
		!idPattern.MatchString(binding.ChannelVersion) || !hexDigest.MatchString(binding.PackageDigest) {
		return ErrUntrusted
	}
	want := officialspec.Binding{Channel: binding.Channel, ChannelVersion: binding.ChannelVersion, PackageDigest: binding.PackageDigest,
		PublisherID: m.PublisherID, PlanID: m.PlanID, ReleaseID: m.ReleaseID, Version: m.Version,
		Model: m.ModelKey, Spec: m.SpecName, ConfigSHA: m.ConfigSHA, ManifestSHA: sha}
	if officialspec.Verify(*proof, want, keys) != nil {
		return ErrUntrusted
	}
	return nil
}
