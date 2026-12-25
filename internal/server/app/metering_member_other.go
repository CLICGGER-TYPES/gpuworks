//go:build !linux || !dqlite

package app

// localMemberID is 0: without the replicated database every server is a
// single node.
func (a *App) localMemberID() int64 { return 0 }
