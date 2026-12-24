package marketplace

import (
	"context"
	"errors"
	"net/url"
)

// This is the human-readable model document, not the distribution archive.
// The configured Hub owns the URL. Never display unbound display metadata as YAML.
func (s *Service) configuration(ctx context.Context, h Hub, d Detail) (string, error) {
	if s.bundle != nil {
		raw := s.bundle.artifact(d.ReleaseID, d.Format)
		if digest(raw) != d.FileSHA {
			return "", ErrMismatch
		}
		a, err := splitArtifact(raw)
		if err != nil {
			return "", err
		}
		return string(a.body), nil
	}
	path := "model.yaml"
	if d.Format == "tar.gz" {
		path = "models/" + d.ModelKey + "/model.yaml"
	}
	var expected string
	var size int64
	for _, f := range d.Files {
		if f.Path == path {
			expected, size = f.SHA256, f.Size
			break
		}
	}
	if expected == "" || size > maxDocument {
		return "", nil
	}
	raw, err := s.get(ctx, h, "plans/"+url.PathEscape(d.PlanID)+"/files?path=model.yaml&release_id="+url.QueryEscape(d.ReleaseID))
	if errors.Is(err, ErrUnavailable) || errors.Is(err, errPlanMissing) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var f struct {
		ReleaseID    string `json:"release_id"`
		ArtifactPath string `json:"artifact_path"`
		Path         string `json:"path"`
		SHA256       string `json:"sha256"`
		Size         int64  `json:"size"`
		MediaType    string `json:"media_type"`
		TextSafe     bool   `json:"text_safe"`
		Content      string `json:"content"`
	}
	if strictJSON(raw, &f) != nil || f.ReleaseID != d.ReleaseID || f.ArtifactPath != path || f.Path != "model.yaml" || !f.TextSafe || f.SHA256 != expected || f.Size != size || int64(len(f.Content)) != size || digest([]byte(f.Content))[7:] != expected {
		return "", ErrMismatch
	}
	return f.Content, nil
}
