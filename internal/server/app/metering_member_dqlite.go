//go:build linux && dqlite

package app

// localMemberID is the cluster member this process runs on, once the member
// route has its identity, and 0 on a server that is no member: it only
// tells metering writer rows apart (ADR 0103 decision 2).
func (a *App) localMemberID() int64 {
	if r, ok := a.ha.(*memberRuntime); ok && r.forward != nil {
		return int64(r.forward.memberID())
	}
	return 0
}
