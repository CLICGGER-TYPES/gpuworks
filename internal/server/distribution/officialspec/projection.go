package officialspec

import (
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/accelerator"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// Field order, JSON escaping and nil vs empty slices are part of the
// flitai-release-v1 and flitai-config-v1 canonical encodings.
type Manifest struct {
	HubID        string   `json:"hub_id"`
	PublisherID  string   `json:"publisher_id"`
	Source       string   `json:"source"`
	PlanID       string   `json:"plan_id"`
	ReleaseID    string   `json:"release_id"`
	Version      string   `json:"version"`
	ModelKey     string   `json:"model_key"`
	SpecName     string   `json:"spec_name"`
	ConfigSHA    string   `json:"config_sha"`
	Capabilities []string `json:"min_client_capabilities"`
	Risks        []Risk   `json:"risks"`
	Files        []File   `json:"files"`
}

type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type previewFile struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	MediaType string `json:"media_type"`
}

// Reconstruct derives the same file list, runtime digest and risk references
// as the channel signer from an already validated single-spec catalog.
// Only the platform can attest to the identity of a community publisher.
// The exposures it returns follow this server's rules and can go beyond the
// ones the signer declared.
func Reconstruct(doc ic.FlatCatalog, tree fs.FS, declared Manifest) (Manifest, []Exposure, string, error) {
	req := Request{Model: declared.ModelKey, Spec: declared.SpecName, Hub: declared.HubID,
		ReleaseID: declared.ReleaseID, Version: declared.Version}
	m, err := project(req, doc, tree)
	if err != nil {
		return Manifest{}, nil, "", err
	}
	if declared.Source == "community" {
		if declared.PublisherID == m.PublisherID || declared.PlanID == m.PlanID {
			return Manifest{}, nil, "", errors.New("reserved official identity")
		}
		m.PublisherID, m.PlanID, m.Source = declared.PublisherID, declared.PlanID, declared.Source
	}
	sp := doc.Models[0].Specs[0]
	risks := DeploymentRisks(sp)
	m.Risks = declaredRisks(m.Risks, risks, declared.Risks)
	return m, risks, WeightSummary(sp.Weights), nil
}

func project(req Request, doc ic.FlatCatalog, tree fs.FS) (Manifest, error) {
	var m Manifest
	if len(doc.Models) != 1 || len(doc.Models[0].Specs) != 1 {
		return m, errors.New("expected one self-contained spec")
	}
	model := &doc.Models[0]
	model.ReadmeEN, model.ReadmeZHCN = "", ""
	sp := model.Specs[0]
	if model.ModelID != req.Model || sp.Name != req.Spec || len(sp.Weights.Sources) == 0 {
		return m, errors.New("selection or weights missing")
	}
	for _, src := range sp.Weights.Sources {
		if (src.Provider != "huggingface" && src.Provider != "modelscope") || src.RepoID == "" {
			return m, errors.New("non-public weights")
		}
	}
	for _, c := range sp.Components {
		if c.ModelID != "" && c.ModelID != req.Model {
			return m, errors.New("cross-model dependency")
		}
	}
	if err := ic.ValidateFlatCatalog(&doc); err != nil {
		return m, err
	}
	wire, err := declaredModel(*model, tree)
	if err != nil {
		return m, err
	}
	flat, err := yaml.Marshal(ic.FlatCatalog{Models: []ic.InferenceModel{wire}})
	if err != nil {
		return m, err
	}
	preview := []previewFile{{"model.yaml", hash(flat), int64(len(flat)), detectMediaType("model.yaml")}}
	if len(sp.Assets) == 0 {
		if _, err := ic.ParseYAML(flat); err != nil {
			return m, err
		}
		m.Files = []File{{"model.yaml", int64(len(flat)), hash(flat)}}
	} else {
		assets := make(map[string][]byte)
		for _, asset := range sp.Assets {
			name := path.Join("models", req.Model, asset.File)
			if !fs.ValidPath(asset.File) || !strings.HasPrefix(asset.File, "assets/") || assets[name] != nil {
				return m, errors.New("invalid or duplicate spec attachment")
			}
			data, err := fs.ReadFile(tree, name)
			if err != nil {
				return m, err
			}
			assets[name] = data
			preview = append(preview, previewFile{asset.File, hash(data), int64(len(data)), detectMediaType(asset.File)})
		}
		// The preview digest uses flat YAML. The delivered tree uses native
		// model YAML plus a deterministic root manifest and only selected assets.
		pkg, err := ic.BuildPackageFS("1970-01-01T00:00:00Z", doc, assets)
		if err != nil {
			return m, err
		}
		if err := fs.WalkDir(pkg, ".", func(name string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := fs.ReadFile(pkg, name)
			if err != nil {
				return err
			}
			if name == "models/"+req.Model+"/model.yaml" {
				data, err = yaml.Marshal(wire)
				if err != nil {
					return err
				}
			}
			m.Files = append(m.Files, File{name, int64(len(data)), hash(data)})
			return nil
		}); err != nil {
			return m, err
		}
		sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	}
	m.HubID, m.PublisherID, m.Source = req.Hub, "pub-official", "official"
	m.PlanID = "pln-" + hash([]byte("official:" + req.Model + ":" + req.Spec))[:16]
	m.ReleaseID, m.Version, m.ModelKey, m.SpecName = req.ReleaseID, req.Version, req.Model, req.Spec
	m.Capabilities = []string{}
	weights := WeightSummary(sp.Weights)
	quant := strings.ToUpper(strings.TrimSpace(sp.Weights.Quantization))
	if quant == "" {
		quant = "BF16"
	}
	if sp.Args == nil {
		sp.Args = []string{}
	}
	m.ConfigSHA = configSHA(req.Model, req.Spec, strings.ToLower(strings.TrimSpace(sp.Engine)), quant, strings.TrimSpace(sp.Image), weights, extractGPULabels(sp.GPUs), sp.Args, sp.PreStartScript, preview)
	m.Risks = []Risk{}
	for _, r := range signedExposures(sp, weights) {
		m.Risks = append(m.Risks, r.Risk)
	}
	return m, nil
}

// Reproduce the Hub's preview identity independently. The YAML hash binds
// fields that are abbreviated in display labels, including full revisions.
func configSHA(modelKey, specName, engine, quantization, image, weights string, gpus []string, args []string, preStartScript string, files []previewFile) string {
	sortedFiles := make([]previewFile, len(files))
	copy(sortedFiles, files)
	sort.Slice(sortedFiles, func(i, j int) bool { return sortedFiles[i].Path < sortedFiles[j].Path })

	sortedGPUs := append([]string(nil), gpus...)
	sort.Strings(sortedGPUs)

	payload := struct {
		Schema         string        `json:"schema"`
		ModelKey       string        `json:"model_key"`
		SpecName       string        `json:"spec_name"`
		Engine         string        `json:"engine"`
		Quantization   string        `json:"quantization"`
		Image          string        `json:"image"`
		Weights        string        `json:"weights"`
		GPUs           []string      `json:"gpus"`
		Args           []string      `json:"args"`
		PreStartScript string        `json:"pre_start_script"`
		Files          []previewFile `json:"files"`
	}{
		Schema:         "flitai-config-v1",
		ModelKey:       modelKey,
		SpecName:       specName,
		Engine:         engine,
		Quantization:   quantization,
		Image:          image,
		Weights:        weights,
		GPUs:           sortedGPUs,
		Args:           args,
		PreStartScript: preStartScript,
		Files:          sortedFiles,
	}
	b, _ := json.Marshal(payload)
	return "sha256:" + hash(b)
}

// WeightSummary is the public, abbreviated representation in signed
// release details. It is for comparisons, never for resolving a download.
func WeightSummary(w ic.Weights) string {
	if len(w.Sources) == 0 {
		return ""
	}
	var parts []string
	for _, s := range w.Sources {
		entry := s.Provider + ":" + s.RepoID
		if s.Revision != "" {
			rev := s.Revision
			if len(rev) > 10 {
				rev = rev[:10]
			}
			entry += "@" + rev
		}
		parts = append(parts, entry)
	}
	return strings.Join(parts, " | ")
}

var knownGPUModels = []struct {
	token string
	label string
}{
	{"910C", "910C"},
	{"910B", "910B"},
	{"H200", "H200"},
	{"H100", "H100"},
	{"H20", "H20"},
	{"B200", "B200"},
	{"B300", "B300"},
	{"GB10", "GB10"},
	{"A100", "A100"},
	{"A800", "A800"},
	{"H800", "H800"},
	{"L40S", "L40S"},
	{"L40", "L40"},
	{"L20", "L20"},
	{"RTX\\s*5090|5090", "RTX 5090"},
	{"RTX\\s*4090|4090", "RTX 4090"},
	{"RTX\\s*PRO\\s*6000|PRO\\s*6000", "RTX PRO 6000"},
	{"3090", "RTX 3090"},
	{"PPU", "PPU"},
	{"MI300", "MI300X"},
}

func extractGPULabels(sel ic.GPUSelector) []string {
	var out []string
	if sel.Name != "" {
		for _, k := range knownGPUModels {
			if regexp.MustCompile("(?i)" + k.token).MatchString(sel.Name) {
				out = append(out, k.label)
			}
		}
	}
	if len(out) == 0 {
		if label := accelerator.CatalogSelectorLabel(sel.Vendor, sel.CC, sel.ArchID); label != "" {
			out = append(out, label)
		}
	}
	return out
}

func detectMediaType(p string) string {
	lower := strings.ToLower(p)
	switch {
	case strings.HasSuffix(lower, ".yaml"), strings.HasSuffix(lower, ".yml"):
		return "text/yaml; charset=utf-8"
	case strings.HasSuffix(lower, ".json"):
		return "application/json; charset=utf-8"
	case strings.HasSuffix(lower, ".py"):
		return "text/x-python; charset=utf-8"
	case strings.HasSuffix(lower, ".sh"):
		return "text/x-shellscript; charset=utf-8"
	case strings.HasSuffix(lower, ".md"):
		return "text/markdown; charset=utf-8"
	case strings.HasSuffix(lower, ".tar.gz"):
		return "application/gzip"
	default:
		return "text/plain; charset=utf-8"
	}
}
