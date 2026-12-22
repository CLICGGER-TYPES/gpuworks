package credentialrotation

import "testing"

// TestRotatingOneCredentialLeavesOtherBusinessesServing builds one platform
// that does everything at once, rotates a node token, an API key and the
// platform SSH key in the middle, and holds that every business row did its
// work before the rotation, kept doing it across it, and does it afterwards
// — on the rotated node too, with the token it was given.
//
//	go test ./internal/integrationtest/credentialrotation -run '^TestRotatingOneCredentialLeavesOtherBusinessesServing$' -count=1 -v -timeout 30m
func TestRotatingOneCredentialLeavesOtherBusinessesServing(t *testing.T) {
	w := newWorld(t)
	rows := w.rows()
	for _, r := range rows {
		if !t.Run(r.cell+"/before", r.before) {
			t.FailNow()
		}
	}
	watch := w.startWatch(t)
	rotated := w.rotate(t)
	close(watch.rotated)
	for _, r := range rows {
		t.Run(r.cell+"/after", func(t *testing.T) { r.after(t, rotated) })
	}
	watch.finish(t, rotated)
}

// rows are the business rows of the matrix's credential-rotation column, in
// the order they run.
func (w *world) rows() []row {
	return []row{
		w.rowModelsList(),
		w.rowBatch(),
		w.rowDeployments(),
		w.rowScale(),
		w.rowSleepWake(),
		w.rowResidency(),
		w.rowPD(),
		w.rowDistributed(),
		w.rowHeal(),
		w.rowEstimate(),
		w.rowClusters(),
		w.rowHubDownload(),
		w.rowPeerSync(),
		w.rowImageSync(),
		w.rowStorageFiles(),
		w.rowNodeFS(),
		w.rowCloudInstall(),
		w.rowSessions(),
		w.rowSettings(),
		w.rowOutboundPolicy(),
		w.rowCatalog(),
		w.rowMaterial(),
		w.rowConsoleReads(),
		w.rowDiagnostics(),
		w.rowLogs(),
		w.rowMetrics(),
		w.rowUsage(),
		w.rowExport(),
		w.rowAssistant(),
		w.rowMCP(),
		w.rowReadiness(),
		w.rowNodeAccess(),
		w.rowSSHKey(),
		w.rowPlugins(),
		// The rotated node's own streams and the console's event stream,
		// opened last so they are open when the rotation starts.
		w.rowTerminal(),
		w.rowLogtail(),
		w.rowEventStream(),
		// Last, so that its run is in flight when the rotation starts.
		w.rowBenchmark(),
	}
}
