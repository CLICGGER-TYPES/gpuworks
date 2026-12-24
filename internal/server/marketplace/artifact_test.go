package marketplace

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
)

func reassemble(t *testing.T, env envelope, body []byte) []byte {
	t.Helper()
	raw, err := json.Marshal(env)
	check(t, err)
	return append([]byte(headerPrefix+b64.EncodeToString(raw)+"\n"), body...)
}

func trustedFixtures(t *testing.T) snapshot {
	t.Helper()
	h := testHub(t)
	keys, err := h.decodeKeys(fixture(t, "keys.json"))
	check(t, err)
	return snapshot{hub: h, keys: keys}
}

func TestArtifactIdentityAndDeclaredRisks(t *testing.T) {
	x := trustedFixtures(t)
	verify := func(data []byte) error {
		a, err := splitArtifact(data)
		if err != nil {
			return err
		}
		_, err = x.verifyArtifact(testNow, a, data)
		return err
	}
	official := fixture(t, "signed/qwen.yaml")
	a, err := splitArtifact(official)
	check(t, err)
	var env envelope
	check(t, strictJSON(a.env, &env))
	proof := env.Official
	env.Official = nil
	if !errors.Is(verify(reassemble(t, env, a.body)), ErrUntrusted) {
		t.Fatal("official accepted without proof")
	}
	wrong := *proof
	wrong.KeyID = env.KeyID
	env.Official = &wrong
	if !errors.Is(verify(reassemble(t, env, a.body)), ErrUntrusted) {
		t.Fatal("accepted platform key as official signer")
	}
	bge, err := splitArtifact(fixture(t, "signed/bge.gpuworks-catalog.tar.gz"))
	check(t, err)
	var other envelope
	check(t, strictJSON(bge.env, &other))
	env.Official = other.Official
	if !errors.Is(verify(reassemble(t, env, a.body)), ErrUntrusted) {
		t.Fatal("cross-release proof accepted")
	}

	raw := fixture(t, "signed/P2-R20.yaml")
	flat, err := splitArtifact(raw)
	check(t, err)
	var community envelope
	check(t, strictJSON(flat.env, &community))
	community.Official = proof
	if !errors.Is(verify(reassemble(t, community, flat.body)), ErrUntrusted) {
		t.Fatal("community promoted to official")
	}
	for _, bad := range [][]byte{
		flat.body, append([]byte("\xef\xbb\xbf"), raw...), append(slices.Clone(raw[:bytes.IndexByte(raw, '\n')+1]), raw...),
		bytes.Replace(raw, []byte("\n"), []byte("\r\n"), 1),
		append([]byte(headerPrefix), bytes.Repeat([]byte("a"), maxHeader)...),
		append(slices.Clone(raw), ' '), make([]byte, MaxArtifactBytes+1),
	} {
		if verify(bad) == nil {
			t.Fatal("invalid envelope or length")
		}
	}

	// Even an authentic platform signature cannot replace the actual
	// configuration, suppress high risks or add unsupported capabilities.
	pub, priv := keyPair(t)
	x.keys.Keys = append(x.keys.Keys, onlineKey{ID: "platform", Public: b64.EncodeToString(pub), Purpose: releasePurpose, Status: "active", NotBefore: testNow.Add(-time.Hour), ExpiresAt: testNow.Add(time.Hour)})
	payload, err := decode64(community.Payload)
	check(t, err)
	for _, tc := range []struct {
		name   string
		change func(*officialspec.Manifest)
	}{
		{"suppressed risks", func(m *officialspec.Manifest) { m.Risks = []officialspec.Risk{} }},
		{"changed reference", func(m *officialspec.Manifest) { m.Risks[0].Field = "spec.other" }},
		{"changed config", func(m *officialspec.Manifest) { m.ConfigSHA = digest([]byte("different")) }},
		{"changed spec", func(m *officialspec.Manifest) { m.SpecName = "another" }},
		{"unknown capability", func(m *officialspec.Manifest) { m.Capabilities = []string{"unknown"} }},
		{"reserved publisher", func(m *officialspec.Manifest) { m.PublisherID = "pub-official" }},
		{"different hub", func(m *officialspec.Manifest) { m.HubID = "another" }},
		{"invalid path", func(m *officialspec.Manifest) { m.Files[0].Path = "../model.yaml" }},
		{"changed contents", func(m *officialspec.Manifest) { m.Files[0].SHA256 = digest(nil)[7:] }},
	} {
		var m officialspec.Manifest
		check(t, json.Unmarshal(payload, &m))
		tc.change(&m)
		var forged envelope
		check(t, json.Unmarshal(signForTest(t, releasePurpose, "platform", priv, m), &forged))
		if verify(reassemble(t, forged, flat.body)) == nil {
			t.Fatal(tc.name)
		}
	}
}

func TestStrictArchiveAndRepacking(t *testing.T) {
	x := trustedFixtures(t)
	raw := fixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	a, err := splitArtifact(raw)
	check(t, err)
	const asset = "models/qwen/qwen3-8b/assets/sampling.json"
	for _, tc := range []string{"repack", "duplicate", "extra", "missing", "escape", "absolute", "symlink", "hardlink", "backslash", "oversize", "many", "extra-dir", "tail", "truncated", "xattr"} {
		t.Run(tc, func(t *testing.T) {
			var buf bytes.Buffer
			g, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
			check(t, err)
			w := tar.NewWriter(g)
			write := func(name string, kind byte, data []byte) {
				h := &tar.Header{Name: name, Mode: 0777, ModTime: testNow, Typeflag: kind, Size: int64(len(data))}
				if tc == "xattr" && name == a.model {
					h.PAXRecords = map[string]string{"SCHILY.xattr.user.comment": "unexpected"}
				}
				check(t, w.WriteHeader(h))
				if len(data) > 0 {
					_, err := w.Write(data)
					check(t, err)
				}
			}
			write("models/", tar.TypeDir, nil)
			for _, name := range []string{a.model, asset, "manifest.yaml"} {
				if tc != "missing" || name != asset {
					write(name, tar.TypeReg, a.files[name].Data)
				}
			}
			switch tc {
			case "duplicate":
				write(asset, tar.TypeReg, a.files[asset].Data)
			case "extra":
				write("extra.txt", tar.TypeReg, nil)
			case "escape":
				write("models/../outside", tar.TypeReg, nil)
			case "absolute":
				write("/outside", tar.TypeReg, nil)
			case "symlink":
				write("link", tar.TypeSymlink, nil)
			case "hardlink":
				write("link", tar.TypeLink, nil)
			case "backslash":
				write("a\\b", tar.TypeReg, nil)
			case "oversize":
				check(t, w.WriteHeader(&tar.Header{Name: "large", Typeflag: tar.TypeReg, Size: maxExpanded + 1}))
			case "many":
				for i := range maxFiles {
					write(fmt.Sprint(i), tar.TypeReg, nil)
				}
			case "extra-dir":
				write("other/", tar.TypeDir, nil)
			}
			if tc != "oversize" && tc != "truncated" {
				check(t, w.Close())
			}
			if tc == "tail" {
				_, err = g.Write([]byte("garbage"))
				check(t, err)
			}
			check(t, g.Close())
			repacked, err := splitArtifact(buf.Bytes())
			if err == nil {
				_, err = x.verifyArtifact(testNow, repacked, buf.Bytes())
			}
			if tc == "repack" {
				check(t, err)
			} else if err == nil {
				t.Fatal("malformed archive accepted")
			}
		})
	}
	badCRC := bytes.Clone(raw)
	badCRC[len(raw)-8] ^= 1
	for _, data := range [][]byte{badCRC, raw[:len(raw)-1], append(bytes.Clone(raw), raw...), append(bytes.Clone(raw), 0)} {
		if _, err = splitArtifact(data); err == nil {
			t.Fatal("invalid gzip stream")
		}
	}
}
