package controller

// Node replacement's memory is that of one controller run: the moves it made
// or read back from the events, and what it read back. On a cluster member a
// run is a term of scheduling leadership (the controller runs only while the
// member leads, app.runLeaderController). While another member leads, it
// moves, undoes and forgets ranks this member does not see, so what this
// member kept is stale as soon as its run ends: the server's count of
// returned work must not read it (returnedRanks answers nothing), and a
// member that leads again must read the moves back from the events rather
// than trust its own (restoreFailovers reads a deployment only once per
// memory).

// lead starts a run's memory of node replacement: the moves are answered
// from then on. end, called when the run returns, drops everything the run
// kept, once its reconcile passes are over.
func (f *nodeFailover) lead() (end func()) {
	f.mu.Lock()
	f.leading = true
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.leading = false
		f.moves, f.noneSince, f.drains, f.repicked, f.restored = nil, nil, nil, nil, nil
	}
}
