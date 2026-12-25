package store

// statementPhase is where a statement of the replicated database failed, as
// the store's classification of database errors reads it (ADR 0147
// decision 3 B, phase classification): only a failure after a COMMIT was
// sent may have committed.
type statementPhase uint8

const (
	// phaseRead is a read outside a transaction, or any statement of a
	// read-only transaction, its COMMIT included.
	phaseRead statementPhase = iota
	// phaseBegin is the BEGIN of a transaction, or the business write gate
	// in front of it.
	phaseBegin
	// phaseStatement is a statement inside a write transaction whose COMMIT
	// was not sent; the transaction rolls back.
	phaseStatement
	// phaseCommit is the COMMIT of a write transaction, or a write outside a
	// transaction that commits on its own, once it was sent.
	phaseCommit
)
