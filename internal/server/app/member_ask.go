//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// ErrMemberAskNotFound means the asked member has no answerer registered for
// the requested module name (for example an older program).
var ErrMemberAskNotFound = errors.New("member has no answerer for module")

// memberAskPrefix starts the member route's paths on which one member asks
// another's module a question (Host.AskMember). Like every request on the
// route it is served only to an admitted member's certificate; unlike a
// forwarded business request it is answered by the member it reaches,
// whether or not that member leads.
const memberAskPrefix = memberRoutePrefix + "ask/"

// serveAsk answers a peer's question to the module named in the path.
func (f *memberForward) serveAsk(w http.ResponseWriter, r *http.Request) {
	if memberCallOf(r.Context()) != memberCallOwn {
		// Only a member's own call is answered; the route decided the kind.
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, memberAskPrefix)
	f.mu.Lock()
	answers := f.answers
	f.mu.Unlock()
	var answer MemberAnswerer
	if answers != nil && moduleName.MatchString(name) {
		answer = answers(name)
	}
	if r.Method != http.MethodPost || answer == nil {
		http.Error(w, "nothing on this member answers that", http.StatusNotFound)
		return
	}
	question, err := io.ReadAll(io.LimitReader(r.Body, MemberQuestionLimit+1))
	if err != nil || len(question) > MemberQuestionLimit {
		http.Error(w, "the question is too large", http.StatusRequestEntityTooLarge)
		return
	}
	out, err := answer(r.Context(), question)
	if err != nil || len(out) > MemberQuestionLimit {
		http.Error(w, "the member has no answer", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(out)
}

// ask sends question to module name on member over the member route and
// returns its answer. The connection is the route's own: this member's
// certificate towards the transport the cluster gives for that member.
func (f *memberForward) ask(ctx context.Context, member uint64, name string, question []byte) ([]byte, error) {
	if len(question) > MemberQuestionLimit {
		return nil, fmt.Errorf("a question to a member is at most %d bytes", MemberQuestionLimit)
	}
	status, out, err := f.call(ctx, member, http.MethodPost, memberAskPrefix+name, nil, question, MemberQuestionLimit)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return nil, fmt.Errorf("%w: %w: member %d module %s", ErrMemberUnreachable, ErrMemberAskNotFound, member, name)
	case status != http.StatusOK:
		return nil, fmt.Errorf("%w: member %d answered %d", ErrMemberUnreachable, member, status)
	case len(out) > MemberQuestionLimit:
		return nil, errors.New("the member's answer is too large")
	}
	return out, nil
}

// call sends one request of this member's own to member over the route's
// connection and returns the answer's status and body, cut one byte past
// limit.
func (f *memberForward) call(ctx context.Context, member uint64, method, path string, header http.Header, body []byte, limit int64) (int, []byte, error) {
	f.mu.Lock()
	address, configured := f.routes[member], f.peerTLS != nil
	f.mu.Unlock()
	if !configured {
		return 0, nil, ErrMemberRouteNotReady
	}
	proxy := f.proxyTo(member)
	if proxy == nil || address == "" {
		return 0, nil, fmt.Errorf("%w: member %d has no route", ErrMemberUnreachable, member)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+address+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if header != nil {
		req.Header = header
	}
	resp, err := proxy.Transport.RoundTrip(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: member %d: %v", ErrMemberUnreachable, member, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: member %d: %v", ErrMemberUnreachable, member, err)
	}
	return resp.StatusCode, out, nil
}

// serving is the forwarder of the generation that serves now; once set there
// is always one.
func (m *memberRoute) serving() (*memberForward, error) {
	if m == nil || m.current.Load() == nil {
		return nil, ErrMemberRouteNotReady
	}
	return m.current.Load(), nil
}

// askMember is Host.AskMember on a cluster member.
func (a *App) askMember(ctx context.Context, member uint64, name string, question []byte) ([]byte, error) {
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || runtime.bundle == nil {
		// Not on a replicated store, or never enrolled in a cluster.
		return nil, ErrNotClusterMember
	}
	if runtime.forward == nil {
		// The route is made when the business handler is, after the
		// modules' Init.
		return nil, ErrMemberRouteNotReady
	}
	return runtime.forward.ask(ctx, member, name, question)
}

// moduleName is the form of a module's name on the member route.
var moduleName = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

// memberAnswerer is the function module name answers the other members
// with; nil when it has none.
func (a *App) memberAnswerer(name string) MemberAnswerer {
	if a == nil {
		return nil
	}
	if own := a.ownBundleAnswerer(name); own != nil {
		return own
	}
	if own := a.ownObservabilityAnswerer(name); own != nil {
		return own
	}
	if own := a.ownStorageHeadroomAnswerer(name); own != nil {
		return own
	}
	if own := a.ownHandoverNoteAnswerer(name); own != nil {
		return own
	}
	if a.ext == nil {
		return nil
	}
	return a.ext.answers[name]
}
