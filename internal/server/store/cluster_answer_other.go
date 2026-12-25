//go:build !linux || !dqlite

package store

// clusterAnswer leaves a database error as it is without the replicated
// database: only a build with the cluster runtime answers with cluster codes,
// and a single server's errors stay as they were (ADR 0147 decision 3).
func clusterAnswer(_ statementPhase, err error) error { return err }
