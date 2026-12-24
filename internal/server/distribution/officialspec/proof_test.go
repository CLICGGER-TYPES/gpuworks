package officialspec

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

func keyPair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, key
}

func channel(t *testing.T, asset bool) (fstest.MapFS, Request, distribution.Keys, ed25519.PrivateKey) {
	t.Helper()
	req := Request{"nightly", "catalog-1", "qwen/qwen3-8b", "h20-bf16-vllm", "flitai", "rel-fixture-a", "v1.0"}
	sp := ic.InferenceSpec{
		Name: req.Spec, Scenario: "balanced", Engine: "vllm", WeightBytes: 16397461266,
		GPUs: ic.GPUSelector{Vendor: "nvidia", Name: "(^|[^A-Za-z0-9])H20([^A-Za-z0-9]|$)"},
		Args: []string{"--dtype", "bfloat16", "--max-model-len", "32768", "--gpu-memory-utilization", "0.90", "--trust-remote-code"},
		Placement: &ic.Placement{Language: "starlark", Resolver: `def resolve(gpu):
    if gpu.count != 1: return reject("single GPU required")
    if gpu.min_memory_gib < 96: return reject("96 GiB required")
    return {"GPU_COUNT": 1, "TP_SIZE": 1}
`},
		Image:          "ghcr.io/tensor-notes/vllm-h20-custom:latest",
		Weights:        ic.Weights{Quantization: "bf16", Sources: []ic.WeightSource{{Provider: "huggingface", RepoID: "tensor-notes/Qwen3-8B-32k-patch"}}},
		PreStartScript: "#!/bin/sh\necho 'H20 preflight fixture'\n",
	}
	files := map[string][]byte{}
	if asset {
		data := []byte("{\"temperature\":0.6,\"top_p\":0.95,\"top_k\":20}\n")
		files["models/"+req.Model+"/assets/sampling.json"] = data
		sp.Assets = []ic.Asset{{File: "assets/sampling.json", SHA256: hash(data), SizeBytes: int64(len(data)), UnpackTo: "/opt/gpuworks/sampling.json"}}
	}
	other := sp
	other.Name = "other"
	other.Assets = nil
	catalog := ic.FlatCatalog{Models: []ic.InferenceModel{{ModelID: req.Model, Source: "user", DisplayTitle: "Qwen3-8B", ContextLength: 32768, Specs: []ic.InferenceSpec{sp, other}}}}
	tree, err := ic.BuildPackageFS("2026-12-17T00:00:00Z", catalog, files)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := ic.PackageDigest(tree)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := ic.PackPackage(&archive, tree); err != nil {
		t.Fatal(err)
	}
	name := hash(archive.Bytes()) + ".tar.gz"
	index := distribution.Index{Schema: distribution.IndexSchema, Channel: req.Channel, Server: distribution.ServerRelease{ReleaseID: "abc1234"},
		TemplateCatalog: &distribution.TemplateCatalog{CatalogFile: distribution.CatalogFile{
			Version: req.ChannelVersion, File: distribution.File{Path: "catalog/templates/" + name, SHA256: hash(archive.Bytes()), Size: int64(archive.Len())},
		}, SchemaVersion: ic.PackageSchemaVersion, PackageDigest: digest}}
	raw, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	public, private := keyPair(t)
	signed, err := distribution.Seal(raw, "channel", private)
	if err != nil {
		t.Fatal(err)
	}
	return fstest.MapFS{req.Channel + ".json": {Data: signed}, name: {Data: archive.Bytes()}}, req, distribution.Keys{"channel": public}, private
}

func TestOfficialProof(t *testing.T) {
	dir, req, keys, channelKey := channel(t, false)
	binding, manifest, err := derive(dir, req, keys)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"risk-6491886282df", "risk-af88059d9012", "risk-cb7c67b3fe81", "032614b36003476cb9d3e82bbc4ada3286bd582bb16125bc575177446eed2b18"} {
		if !bytes.Contains(manifest, []byte(want)) {
			t.Fatalf("missing %s in %s", want, manifest)
		}
	}
	if binding.ManifestSHA != "sha256:"+hash(manifest) {
		t.Fatalf("wrong binding %+v", binding)
	}
	pub, key := keyPair(t)
	proof, err := sign(dir, req, manifest, "official", key, keys)
	if err != nil {
		t.Fatal(err)
	}
	trusted := distribution.Keys{"official": pub}
	if err := Verify(proof, binding, trusted); err != nil {
		t.Fatal(err)
	}
	wrongKey, _ := keyPair(t)
	if Verify(Proof{}, binding, trusted) == nil || Verify(proof, binding, distribution.Keys{"official": wrongKey}) == nil || Verify(proof, binding, nil) == nil {
		t.Fatal("missing, mis-signed or revoked proof accepted")
	}
	for _, p := range []*string{&binding.Channel, &binding.ChannelVersion, &binding.PackageDigest, &binding.PublisherID, &binding.PlanID, &binding.ReleaseID, &binding.Version, &binding.Model, &binding.Spec, &binding.ConfigSHA, &binding.ManifestSHA} {
		old := *p
		*p = old + "-other"
		if Verify(proof, binding, trusted) == nil {
			t.Fatalf("reused proof across %q", old)
		}
		*p = old
	}
	for _, bad := range [][]byte{nil, append(bytes.Clone(manifest), '\n'), bytes.Replace(manifest, []byte("high"), []byte("notice"), 1), bytes.Replace(manifest, []byte("official"), []byte("community"), 1), append([]byte(`{"hub_id":"x",`), manifest[1:]...)} {
		if _, err := sign(dir, req, bad, "official", key, keys); err == nil {
			t.Fatal("signed mismatched manifest")
		}
	}
	if _, err := sign(dir, req, manifest, "official", channelKey, keys); err == nil {
		t.Fatal("reused distribution private key")
	}
	if _, err := Sign(dir, req, manifest, "official", key); !errors.Is(err, distribution.ErrUntrusted) {
		t.Fatalf("test key accepted by production channel: %v", err)
	}
}

func TestPreserveDeclaredSizes(t *testing.T) {
	dir, req, keys, _ := channel(t, true)
	payload, _, err := distribution.Open(dir["nightly.json"].Data, keys)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := distribution.ParseIndex(payload, req.Channel)
	if err != nil {
		t.Fatal(err)
	}
	a, err := ic.ReadPackageArchive(bytes.NewReader(dir[idx.TemplateCatalog.SHA256+".tar.gz"].Data))
	if err != nil {
		t.Fatal(err)
	}
	doc, _, err := a.SelectSpec(req.Model, req.Spec)
	if err != nil {
		t.Fatal(err)
	}
	asset := &doc.Models[0].Specs[0].Assets[0]
	for _, size := range []int64{0, 44, 45} {
		asset.SizeBytes = size
		raw, err := ic.MarshalModelYAML(doc.Models[0])
		if err != nil {
			t.Fatal(err)
		}
		asset.SizeBytes = 44 // reader fills this from actual bytes
		fs := fstest.MapFS{"models/" + req.Model + "/model.yaml": {Data: raw}}
		wire, err := declaredModel(doc.Models[0], fs)
		if size == 45 && err == nil {
			t.Fatal("accepted a false declared size")
		}
		if size != 45 && (err != nil || wire.Specs[0].Assets[0].SizeBytes != size || asset.SizeBytes != 44) {
			t.Fatalf("size %d: declaration or runtime size changed, %v", size, err)
		}
	}
}

func TestOfficialAttachmentAndChannel(t *testing.T) {
	dir, req, keys, channelKey := channel(t, true)
	_, raw, err := derive(dir, req, keys)
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 3 || m.Files[0].Path != "manifest.yaml" || m.Files[1].Path != "models/qwen/qwen3-8b/assets/sampling.json" || m.Files[1].SHA256 != "09945e315011f9eeb980102f84acf753385f305c5e236910f77e0ff7e37221db" || m.Files[2].Path != "models/qwen/qwen3-8b/model.yaml" {
		t.Fatalf("unexpected selection %+v", m.Files)
	}
	_, key := keyPair(t)
	if _, err := sign(dir, req, raw, "official", key, keys); err != nil {
		t.Fatal(err)
	}
	if _, err := sign(dir, req, bytes.Replace(raw, []byte(m.Files[1].SHA256), []byte(strings.Repeat("f", 64)), 1), "official", key, keys); err == nil {
		t.Fatal("attested a changed asset")
	}
	for _, p := range []*string{&req.Model, &req.Spec, &req.ChannelVersion, &req.Channel} {
		prev := *p
		*p = "missing"
		if _, _, err := derive(dir, req, keys); err == nil {
			t.Fatal("accepted mismatched selection")
		}
		*p = prev
	}
	payload, _, err := distribution.Open(dir["nightly.json"].Data, keys)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := distribution.ParseIndex(payload, req.Channel)
	if err != nil {
		t.Fatal(err)
	}
	archive := dir[idx.TemplateCatalog.SHA256+".tar.gz"].Data
	archive[0] ^= 1
	if _, _, err := derive(dir, req, keys); err == nil {
		t.Fatal("accepted corrupt archive")
	}
	archive[0] ^= 1
	idx.TemplateCatalog.PackageDigest = strings.Repeat("f", 64)
	payload, err = json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	dir["nightly.json"].Data, err = distribution.Seal(payload, "channel", channelKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := derive(dir, req, keys); err == nil {
		t.Fatal("ignored signed native package digest")
	}
}
