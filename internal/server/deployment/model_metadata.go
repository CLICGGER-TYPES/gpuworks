package deployment

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// FetchModelMeta reads a model's metadata at the addresses the site rules
// give the management node (planning.ServerFetchCandidates); sourceURL is an
// HTTP directory's own address. It is the one way the server reads a
// model's source - registration, refresh, templates and deployment admission
// all come here. Reaching nothing is not an error: the metadata is simply
// empty, and ModelSourceNotice says why where a person is told.
func (s *Service) FetchModelMeta(ctx context.Context, source, repo, revision, subfolder, sourceURL string) (*modelmeta.Meta, error) {
	candidates, err := planning.ServerFetchCandidates(s.d.Store, source, sourceURL)
	if containsProductCode(err, messages.ErrorModelMetadataForbidden) {
		return &modelmeta.Meta{}, nil
	}
	if err != nil {
		return nil, err
	}
	read := s.d.FetchModelMeta
	if read == nil {
		read = s.d.ReadModelMeta
	}
	if read == nil {
		return &modelmeta.Meta{}, nil
	}
	return read(ctx, source, repo, revision, subfolder, candidates)
}

// RegisteredModelMeta re-reads a model's metadata from its own source.
func (s *Service) RegisteredModelMeta(ctx context.Context, model *store.Model) (*modelmeta.Meta, error) {
	return s.FetchModelMeta(ctx, model.Source, model.SourceID, model.Revision, model.ArtifactSubfolder, model.SourceURL)
}

// ModelSourceNotice says why a read of a model's source returned nothing
// usable, or nil when it did. The site's own answer comes first: it has no
// such repository or revision, or refuses access to it. Otherwise the rules
// chosen for the management node forbid every address, or it reached none of
// the ones they give; those two point at the rules, where a site rule can be
// chosen for the management node.
func ModelSourceNotice(rules planning.PullSourceRulesReader, meta *modelmeta.Meta, model *store.Model) *dto.ProductMessage {
	if HasModelFacts(meta) {
		return nil
	}
	source, sourceURL := model.Source, model.SourceURL
	status := 0
	if meta != nil {
		status = meta.Answer.Status
		if code := sourceAnswerCode(meta.Answer.Outcome); code != "" {
			params := map[string]any{"source": source, "repo": model.SourceID, "host": SourceHost(meta.Answer.Endpoint), "status": status}
			if code == messages.ErrorModelRevisionNotFound {
				params["revision"] = model.Revision
			}
			return ProductMessage(productError(code, fmt.Sprintf("%s answered %d for %s", params["host"], status, model.SourceID), params))
		}
	}
	candidates, err := planning.ServerFetchCandidates(rules, source, sourceURL)
	if containsProductCode(err, messages.ErrorModelMetadataForbidden) {
		return ProductMessage(err)
	}
	hosts := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if parsed, err := url.Parse(candidate); err == nil && parsed.Host != "" {
			hosts = append(hosts, parsed.Host)
		}
	}
	params := map[string]any{"source": source, "hosts": strings.Join(hosts, ", "), "route": "/api/v1/pull/source-rules"}
	if status != 0 {
		params["status"] = status
	}
	return ProductMessage(productError(messages.ErrorModelMetadataUnreachable, "the management node reached none of "+strings.Join(hosts, ", "), params))
}

// sourceAnswerCode is the product code of what a site said about a
// repository; empty when it said nothing definite (unreachable, or read).
func sourceAnswerCode(outcome modelmeta.Outcome) string {
	switch outcome {
	case modelmeta.OutcomeRepoNotFound:
		return messages.ErrorModelRepoNotFound
	case modelmeta.OutcomeRevisionNotFound:
		return messages.ErrorModelRevisionNotFound
	case modelmeta.OutcomeDenied:
		return messages.ErrorModelRepoAccessDenied
	}
	return ""
}

// SourceHost is the host of an address a source was read at, or the address
// itself when it names none.
func SourceHost(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return address
}
