package proxy

import "net/http"

// engineAuthTransport gives every request the gateway sends to an instance
// the bearer token that instance's engine demands (candidate.engineKey), and
// nothing otherwise: the client's own Authorization is the platform's key,
// already removed (serveTarget), and never reaches an engine. The instance is
// the one the request is dialed to - a retry's current replica, or the
// target - so a retry to a replica with another key carries that key.
type engineAuthTransport struct{ base http.RoundTripper }

func (t *engineAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	key := ""
	if tgt, ok := req.Context().Value(targetKey).(target); ok {
		key = tgt.engineKey
	}
	if a, ok := req.Context().Value(attemptKey).(*routeAttempt); ok && a != nil && a.current != nil {
		key = a.current.c.engineKey
	}
	if key == "" && req.Header.Get("Authorization") == "" {
		return t.base.RoundTrip(req)
	}
	// A RoundTripper must not modify the request it is given.
	out := req.Clone(req.Context())
	if key == "" {
		out.Header.Del("Authorization")
	} else {
		out.Header.Set("Authorization", "Bearer "+key)
	}
	return t.base.RoundTrip(out)
}
