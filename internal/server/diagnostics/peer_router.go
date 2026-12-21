package diagnostics

import (
	"context"
	"io"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// PeerRouterModule is the name the member route asks a member's diagnostics
// collections by (/_member/ask/diagnostics).
const PeerRouterModule = "diagnostics"

// PeerRouter reaches the diagnostics collections the other members of a
// control-plane cluster keep, over injected member-route callbacks (ADR 0120
// decision 3): a question for the list, a stream for an archive. Local is this
// member's manager, which answers the other members' questions.
type PeerRouter struct {
	Local       *Manager
	ListMembers func(context.Context) ([]memberdata.Member, error)
	AskMember   func(context.Context, memberdata.Member, []byte) ([]byte, error)
	OpenMember  func(context.Context, memberdata.Member, string) (io.ReadCloser, int64, error)
}

var _ BundlePeers = (*PeerRouter)(nil)

// Members are the members the route knows, this one marked Self.
func (p *PeerRouter) Members(ctx context.Context) ([]memberdata.Member, error) {
	return p.ListMembers(ctx)
}

// AskBundles asks member's diagnostics over the member route.
func (p *PeerRouter) AskBundles(ctx context.Context, member memberdata.Member, question []byte) ([]byte, error) {
	return p.AskMember(ctx, member, question)
}

// OpenBundle streams member's archive over the member route.
func (p *PeerRouter) OpenBundle(ctx context.Context, member memberdata.Member, id string) (io.ReadCloser, int64, error) {
	return p.OpenMember(ctx, member, id)
}
