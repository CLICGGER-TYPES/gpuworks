package hub

import "gpuworks.ai/gpuworks/internal/server/messages"

// sessionEndedError is an RPC to a node that did not get an answer because
// the node's session ended: it closed while the call waited, or there was no
// session when the call was made. It names the node, so a caller that talks
// to two nodes (a peer copy) knows whose session ended, and unwraps to a
// typed NODE_OFFLINE product error carrying the node parameter so HTTP
// handlers classify it via errors.As without string matching (ADR 0067).
type sessionEndedError struct {
	nodeUUID string
	// notConnected is a call made with no session for the node.
	notConnected bool
	product      *messages.ProductError
}

func (e *sessionEndedError) Error() string {
	if e.notConnected {
		return "node not connected: " + e.nodeUUID
	}
	return "node session closed: " + e.nodeUUID
}

func (e *sessionEndedError) Unwrap() error {
	if e.product == nil {
		return nil
	}
	return e.product
}

// SessionEndedNodeUUID identifies the node whose session ended.
func (e *sessionEndedError) SessionEndedNodeUUID() string { return e.nodeUUID }

func sessionClosed(nodeUUID string) error {
	return &sessionEndedError{
		nodeUUID: nodeUUID,
		product:  messages.NewProductError(messages.ErrorNodeOffline, "node session closed: "+nodeUUID, map[string]any{"node": nodeUUID}),
	}
}

func sessionClosedWithCause(nodeUUID string, cause error) error {
	return &sessionEndedError{
		nodeUUID: nodeUUID,
		product:  messages.WrapProductError(messages.ErrorNodeOffline, "node session closed: "+nodeUUID, map[string]any{"node": nodeUUID}, cause),
	}
}

func nodeNotConnected(nodeUUID string) error {
	return &sessionEndedError{
		nodeUUID:     nodeUUID,
		notConnected: true,
		product:      messages.NewProductError(messages.ErrorNodeOffline, "node not connected: "+nodeUUID, map[string]any{"node": nodeUUID}),
	}
}
