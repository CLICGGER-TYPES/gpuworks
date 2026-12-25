package app

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/distribution"
)

// The console's channel client (update checks, the notice bell, the usage
// report and catalog updates all share it) is the edition's profile over the
// server's own outbound transport.
func TestOutsideSourcesUseTheEditionsProfile(t *testing.T) {
	application, _ := newTestApp(t, "gpuworks-test-password-2026")
	t.Cleanup(func() { _ = application.Store().Close() })
	privateHosts := func() []string { return nil }

	community := outsideSources(application.Store(), privateHosts, distribution.Profile{}, nil).Channel
	if community.Edition != distribution.EditionCommunity || !slices.Equal(community.Sources, distribution.DefaultSources) || !community.Published ||
		community.HTTP == nil || community.HTTP.Transport == nil {
		t.Fatalf("community channel = %+v", community)
	}

	keys := distribution.Keys{"acme-1": distribution.TrustedKeys()["gpuworks-dist-1"]}
	acme := outsideSources(application.Store(), privateHosts, distribution.Profile{Edition: "acme", Sources: []string{"https://acme.example"}, Keys: keys}, nil).Channel
	if acme.Edition != "acme" || !slices.Equal(acme.Sources, []string{"https://acme.example"}) || !acme.Published || len(acme.Keys) != 1 ||
		acme.HTTP == nil || acme.HTTP.Transport == nil {
		t.Fatalf("edition channel = %+v", acme)
	}
}

type harnessTransport struct{ asked []string }

func (h *harnessTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	h.asked = append(h.asked, req.URL.Host)
	return nil, errors.New("harness: refused")
}

// A harness's transport (Config.OutsideTransport) carries the channel and
// the community browser alike, in place of the server's outbound transport:
// neither request is resolved or dialled, and the harness sees both hosts.
func TestOutsideSourcesGoThroughAHarnessTransport(t *testing.T) {
	application, _ := newTestApp(t, "gpuworks-test-password-2026")
	t.Cleanup(func() { _ = application.Store().Close() })
	harness := &harnessTransport{}
	profile := distribution.Profile{Edition: "acme", Sources: []string{"https://channel.acme.test"}, Keys: distribution.TrustedKeys()}
	outside := outsideSources(application.Store(), func() []string { return nil }, profile, harness)

	if _, err := outside.Channel.FetchIndex(t.Context(), distribution.ChannelRelease); err == nil || !strings.Contains(err.Error(), "harness: refused") {
		t.Fatalf("channel read = %v, want the harness's refusal", err)
	}
	if _, err := outside.Community.Browse(t.Context(), "vllm/vllm-openai", nil); err == nil || !strings.Contains(err.Error(), "harness: refused") {
		t.Fatalf("community browse = %v, want the harness's refusal", err)
	}
	if len(harness.asked) < 2 || harness.asked[0] != "channel.acme.test" || slices.Contains(harness.asked[1:], "channel.acme.test") {
		t.Fatalf("the harness was asked %q, want the channel and then a registry", harness.asked)
	}
}
