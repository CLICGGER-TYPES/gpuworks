package store

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// commitSent marks the request's write ledger with a COMMIT of a
// transaction begun with ctx, before it is sent, and tells the ledger's
// observer. A single server marks here: the ledger and its route tables are
// the same in every build, so a refusal a single server makes after a commit
// (a node's reconnecting session, for one) is an unknown outcome there too.
// On a replicated store the connection layer marks as well, right before the
// COMMIT leaves (cluster's transaction connector, ADR 0147 decision 3 B); a
// second mark is harmless, since the ledger only asks whether anything was
// marked. It is also the point a route's counting test sees every COMMIT at,
// in both builds, and with it the context the COMMIT carried: a COMMIT
// without the request's ledger is one the ledger could not have marked.
func commitSent(ctx context.Context) {
	rpccontext.Sending(ctx, rpccontext.CommitSend)
}

// writeSent is commitSent for a statement outside a transaction that is not
// a read: it commits on its own (on a cluster member inside a transaction of
// its own, replicatedWriterPool.ExecContext).
func (p *watchedPool) writeSent(ctx context.Context, query string) {
	if p.inTx || readStatement(query) {
		return
	}
	commitSent(ctx)
}
