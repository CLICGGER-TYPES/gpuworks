package app

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/download"
	"gpuworks.ai/gpuworks/internal/agent/modelfetch"
	"gpuworks.ai/gpuworks/internal/agent/modelscan"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/modelrepo"
)

const modelCompleteMarker = modelscan.CompletionMarker

type modelCompletion struct {
	Version   int              `json:"version"`
	Source    string           `json:"source"`
	SourceID  string           `json:"source_id"`
	Revision  string           `json:"revision"`
	Subfolder string           `json:"subfolder,omitempty"`
	Files     []modelrepo.File `json:"files"`
	Bytes     int64            `json:"bytes"`
	Created   time.Time        `json:"created_at"`
}

// modelDownload is a running download of one model file task. While it is
// registered it is the only writer of its target directory: eviction cancels
// it and waits for done before it removes anything, so a transfer can never
// outlive the delete and write into, or recreate, the evicted directory.
type modelDownload struct {
	transferID string
	copy       bool
	target     string
	cancel     context.CancelFunc
	done       chan struct{}
}

// reconcileModelFile ensures a model repo is present at its target path,
// downloading it (all repo files) in the background if needed and reporting
// progress. Idempotent: a repo already present short-circuits to "present".
// A task from the server is the newest word on its key, so whatever was parked
// for the key is replaced by it.
func (m *nodeModels) reconcileModelFile(ctx context.Context, mf proto.ModelFileTask) {
	if mf.DesiredState == "present" && m.downloadTaskStopped(mf) {
		return
	}
	if mf.DesiredState == "paused" {
		m.deps.storage().dropTransfer(mf.Key, mf.TransferID)
	} else {
		m.deps.storage().drop(mf.Key)
	}
	m.reconcileModelFileTask(ctx, mf, false)
}

// reconcileModelFileTask is reconcileModelFile for a task that is not already
// replacing the parked one: retry marks a task run from a queue snapshot, which
// acts only while it is still the task parked for its key.
func (m *nodeModels) reconcileModelFileTask(ctx context.Context, mf proto.ModelFileTask, retry bool) {
	s := m.deps.storage()
	fail := func(err error) {
		if s.settle(mf, retry) {
			m.failModelFile(mf, err)
		}
	}
	if mf.DesiredState != "present" {
		// Withdrawn: a task parked for its storage must not run when the
		// storage recovers, and the transfer that was writing for it stops.
		m.dlMu.Lock()
		if mf.DesiredState == "paused" && mf.TransferID != "" {
			m.fenceDownloadLocked(mf.Key, mf.TransferID)
		}
		if active := m.downloading[mf.Key]; active != nil && (mf.TransferID == "" || mf.TransferID == active.transferID) {
			active.cancel()
		}
		m.dlMu.Unlock()
		m.deps.progress().discard(modelFileProgressKey(mf.Key))
		return
	}
	// Resolve the (possibly relative) target path to an absolute one under the
	// task's storage root — docker bind mounts require absolute paths. A task
	// for a storage that is not usable here yet waits for the next storage
	// check instead of writing into a bare mount point.
	root, ready, err := m.storageRoot(mf)
	if err != nil {
		fail(err)
		return
	}
	if !ready {
		m.waitForStorage(mf, retry)
		return
	}
	absTarget, err := resolveStorageTarget(root, taskTarget(mf))
	if err != nil {
		fail(err)
		return
	}
	// A write into a shared storage is assembled in a staging directory and
	// renamed into place, so other nodes never see a half-written model.
	workDir := absTarget
	if strings.TrimSpace(mf.Staging) != "" {
		if workDir, err = stagingWorkDir(root, mf.Staging); err != nil {
			fail(err)
			return
		}
	}

	if m.copyTaskRunning(mf, retry) {
		return
	}
	// Public downloads are trusted only with a completion marker whose entire
	// file manifest still matches disk. Peer transfers are installed atomically,
	// and registered paths are an explicit user assertion, so those may use the
	// local structural validation while still reporting their real byte size.
	// The marker lives on the storage, which may be a hung NFS mount: it is read
	// outside dlMu, which every download and eviction on the node takes.
	marker, size, complete, err := completionOnDiskForTask(m, mf, absTarget)
	if err != nil {
		m.deps.log().Debug("model file check postponed: the storage did not answer", "key", mf.Key, "path", absTarget, "err", err)
		s.park(mf, false, retry) // the next storage check retries it; an immediate retry would only spin
		return
	}
	if complete {
		if !s.settle(mf, retry) {
			return
		}
		m.reportModelFile(proto.ModelFileStatus{
			Key: mf.Key, State: proto.MFPresent, Path: absTarget,
			BytesTotal: size, BytesDone: size,
			Revision:    manifestRevision(marker.Files),
			Acquisition: mf.Acquisition, TransferID: mf.TransferID,
		})
		return
	}
	copyWriter := mf.Acquisition == proto.ModelAcquireCopy
	if copyWriter || mf.Acquisition == proto.ModelAcquireDownload {
		// Past a remount's gate before dlMu (storages_remount.go).
		leave, parked := s.enterOrPark(ctx, mf, absTarget, retry, m.reportModelFile)
		if parked {
			return
		}
		defer leave()
	}
	m.dlMu.Lock()
	if retry && !s.isParked(mf) { // evicted or replaced while the marker was read
		m.dlMu.Unlock()
		return
	}
	if m.downloading[mf.Key] != nil { // started while the marker was read
		m.dlMu.Unlock()
		s.settle(mf, retry)
		return
	}
	if (copyWriter || mf.Acquisition == proto.ModelAcquireDownload) && !m.writerSlotAvailableLocked(mf.Key, absTarget, copyWriter) {
		parkWriterModelFileForTask(m, mf, retry)
		m.dlMu.Unlock()
		return
	}
	if copyWriter || mf.Acquisition == proto.ModelAcquireDownload {
		// Claiming the queue entry and registering the writer happen under the
		// same dlMu hold that checked the slot, so an owner returning cannot
		// miss this task and eviction cannot slip between the check and the start.
		if !s.settle(mf, retry) {
			m.dlMu.Unlock()
			return
		}
		if copyWriter {
			m.startTransferLocked(ctx, mf.Key, absTarget, true, mf.TransferID, func(ctx context.Context) {
				m.copyModelDir(ctx, mf, workDir, absTarget)
			})
			return
		}
		m.startTransferLocked(ctx, mf.Key, absTarget, false, mf.TransferID, func(ctx context.Context) {
			m.downloadRepo(ctx, mf, workDir, absTarget)
		})
		return
	}
	m.dlMu.Unlock()
	if !s.settle(mf, retry) {
		return
	}
	trustedAtomicPeer := mf.Acquisition == proto.ModelAcquirePeer && mf.TransferID != ""
	if mf.Acquisition == proto.ModelAcquireRegistered || trustedAtomicPeer {
		if size, err := validateModelDir(absTarget); err == nil {
			m.reportModelFile(proto.ModelFileStatus{
				Key: mf.Key, State: proto.MFPresent, Path: absTarget,
				BytesTotal: size, BytesDone: size,
				Acquisition: mf.Acquisition, TransferID: mf.TransferID,
			})
		} else if mf.Acquisition == proto.ModelAcquireRegistered && os.IsNotExist(err) {
			m.reportModelFile(proto.ModelFileStatus{
				Key: mf.Key, State: proto.MFAbsent, Path: absTarget,
				Acquisition: proto.ModelAcquireRegistered,
				Message:     "registered model path is absent: " + err.Error(),
			})
		} else if trustedAtomicPeer && os.IsNotExist(err) && modelscan.MissingDirectory(nil, absTarget) {
			// A receiver installs the directory before it leaves modelSyncs,
			// so seeing no receiver under one hold cannot be a transfer that
			// is about to report the copy present.
			m.syncMu.Lock()
			receiving := m.modelSyncs[mf.Key] != nil
			m.syncMu.Unlock()
			// The server takes this back only from a row it holds as ready
			// (store.UpdateModelFileStatus): a copy it recorded and this
			// node no longer has.
			if !receiving {
				m.reportModelFile(proto.ModelFileStatus{
					Key: mf.Key, State: proto.MFAbsent, Path: absTarget,
					Acquisition: proto.ModelAcquirePeer, TransferID: mf.TransferID,
				})
			}
		}
	}
}

// startTransferLocked registers a transfer that writes target under key in
// m.downloading and runs it in the background. The caller holds m.dlMu and has
// checked that nothing is registered under key; startTransferLocked releases it.
func (m *nodeModels) startTransferLocked(ctx context.Context, key, target string, copyWriter bool, transferID string, run func(ctx context.Context)) {
	runCtx, cancel := context.WithCancel(ctx)
	active := &modelDownload{target: target, cancel: cancel, done: make(chan struct{}), copy: copyWriter, transferID: transferID}
	if m.downloading == nil {
		m.downloading = map[string]*modelDownload{}
	}
	m.downloading[key] = active
	m.dlMu.Unlock()
	go func() {
		defer close(active.done)
		defer func() {
			if runCtx.Err() != nil {
				m.deps.progress().discard(modelFileProgressKey(key))
			}
			m.dlMu.Lock()
			removed := false
			if m.downloading[key] == active {
				delete(m.downloading, key)
				removed = true
			}
			m.dlMu.Unlock()
			if removed {
				m.wakeModelWriters(ctx)
			}
		}()
		defer cancel()
		run(runCtx)
	}()
}

// downloadRepo reports nothing once ctx is canceled: whoever canceled it (agent
// shutdown, or an eviction that has already removed the files) owns the
// outcome, and a late "failed" or "present" would land on whatever the server
// recorded for this model afterwards.
func (m *nodeModels) downloadRepo(ctx context.Context, mf proto.ModelFileTask, absTarget, finalTarget string) {
	report := func(st proto.ModelFileStatus) {
		if ctx.Err() == nil {
			// The server names every download it prepares; echoing the name is
			// what lets it drop the reports of a download it has since replaced.
			st.TransferID = mf.TransferID
			m.reportModelFileContext(ctx, st)
		}
	}
	report(proto.ModelFileStatus{Key: mf.Key, State: proto.MFDownloading, Path: absTarget, Acquisition: proto.ModelAcquireDownload})
	failWithCode := func(err error, revision string, total int64, code string) {
		state := proto.MFFailed
		if modelDiskFull(err) {
			state = proto.MFInsufficientDisk
		}
		report(proto.ModelFileStatus{
			Key: mf.Key, State: state, Path: absTarget, Revision: revision,
			BytesTotal: total, BytesDone: modelRepoBytesDone(absTarget),
			Message: err.Error(), Acquisition: proto.ModelAcquireDownload, TransferErrorCode: code,
		})
	}
	fail := func(err error, revision string, total int64) { failWithCode(err, revision, total, "") }

	net := m.deps.network()
	// Where the files come from, as the console shows it while they arrive:
	// the address the fetch is at, why it left the one before, and a wait the
	// source asked for.
	from := newFetchMessage(proto.ModelFileStatus{Key: mf.Key, State: proto.MFDownloading, Path: absTarget, Acquisition: proto.ModelAcquireDownload}, report)
	say := from.set
	var cooler modelfetch.Cooler
	if regs := m.deps.registries(); regs != nil {
		cooler = regs
	}
	log := m.deps.log()
	fetcher, err := modelfetch.New(modelfetch.Config{
		Source: mf.Source, Repo: mf.SourceID, Candidates: fetchCandidates(mf, net),
		Client: func(base string) (*http.Client, error) {
			return modelSourceClient(mf.Source, base, net)
		},
		Cooler: cooler,
		Logins: m.deps.modelLogins(),
		OnSwitch: func(s modelfetch.Switch) {
			log.Warn("model download moved to the next source", "key", mf.Key, "from", s.From, "to", s.To, "reason", s.Reason)
			say(switchedMessage(s))
		},
		OnRetry: func(file string, attempt, attempts int, delay time.Duration, err error) {
			log.Warn("model file download interrupted; retrying",
				"file", file, "attempt", attempt, "attempts", attempts, "retry_in", delay.String(), "err", err)
			from.retrying(file, err, attempt, attempts, delay)
		},
	})
	if err != nil {
		fail(fmt.Errorf("model source: %w", err), "", 0)
		return
	}
	say(downloadingFrom(fetcher.Host()))
	files, err := fetcher.List(ctx, mf.Revision)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		failWithCode(err, "", 0, modelfetch.ListingErrorCode(err))
		return
	}
	files, err = selectRepoSubfolder(files, mf.Subfolder)
	if err != nil {
		fail(fmt.Errorf("select repository subfolder: %w", err), "", 0)
		return
	}
	pinnedRevision := manifestRevision(files)
	total, err := validateRepoManifest(files)
	if err != nil {
		fail(fmt.Errorf("invalid repository manifest: %w", err), "", 0)
		return
	}
	// A source whose listing prints sizes for people cannot be held to them:
	// disk admission, completeness and progress all have to allow for the
	// rounding until the transfer reports each file's real length.
	approximate := modelrepo.SizeIsApproximate(mf.Source)
	removeStaleRepoSidecars(log, mf.Key, absTarget, files, approximate)
	// A legacy cache may predate completion markers. Validate every repository
	// file and backfill the marker without downloading the model again.
	if present, _ := repoFilesPresent(absTarget, files, approximate); present {
		if _, err := validateModelDir(absTarget); err == nil {
			measured, err := writeCompletionMarker(absTarget, mf, files)
			if err != nil {
				fail(fmt.Errorf("write completion marker: %w", err), pinnedRevision, total)
				return
			}
			if err := installStagedModel(absTarget, finalTarget, mf); err != nil {
				fail(err, pinnedRevision, total)
				return
			}
			report(proto.ModelFileStatus{
				Key: mf.Key, State: proto.MFPresent, BytesTotal: measured, BytesDone: measured,
				Path: finalTarget, Revision: pinnedRevision, Acquisition: proto.ModelAcquireDownload,
			})
			return
		}
	}
	remaining := total
	for _, file := range files {
		dest, destErr := modelRepoDestination(absTarget, file.Path)
		if destErr != nil {
			continue
		}
		if _, complete := repoFileMeasured(dest, file.Size, approximate); complete {
			remaining -= file.Size
		}
	}
	if remaining < 0 {
		remaining = 0
	}
	if err := m.checkDownloadSpace(mf.StorageID, absTarget, admissionBytes(remaining, approximate)); err != nil {
		fail(err, pinnedRevision, total)
		return
	}

	estimate := newRepoSizeEstimate(files, total)
	var done atomic.Int64 // completed-file bytes
	for index, f := range files {
		dest, err := modelRepoDestination(absTarget, f.Path)
		if err != nil {
			fail(err, pinnedRevision, estimate.Total())
			return
		}
		if size, complete := repoFileMeasured(dest, f.Size, approximate); complete {
			estimate.correct(index, size)
			done.Add(size)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			fail(err, pinnedRevision, estimate.Total())
			return
		}
		downloadRevision := mf.Revision
		if mf.Source == modelrepo.SourceMS && strings.TrimSpace(f.Revision) != "" {
			downloadRevision = f.Revision
		}
		base := done.Load()
		from.at(base, estimate.Total(), pinnedRevision)
		err = fetcher.Fetch(ctx, modelfetch.File{
			Path: f.Path, Revision: downloadRevision, Dest: dest,
			Concurrency: 4, RateLimitKBs: mf.RateLimitKBs,
		}, func(p download.Progress) {
			// The response carries this file's real length, which replaces the
			// listing's estimate for it as soon as the transfer starts. A
			// listing that already stated the size keeps its own number, so a
			// transfer that disagrees with it is still caught as a corrupt
			// download rather than redefining what was expected.
			if approximate {
				estimate.correct(index, p.Total)
			}
			from.progress(proto.ModelFileStatus{
				Key: mf.Key, State: proto.MFDownloading,
				Revision:   pinnedRevision,
				BytesTotal: estimate.Total(), BytesDone: base + p.Done,
				RateBytesPerS: p.RateBytesPerS, Path: absTarget,
				Acquisition: proto.ModelAcquireDownload,
			})
		})
		if err != nil {
			if ctx.Err() != nil {
				return // shutting down
			}
			fail(err, pinnedRevision, estimate.Total())
			return
		}
		// Only a listing that could not state the size gets corrected from
		// disk. A repository API states exact sizes, and a downloaded file
		// that does not match one is a corrupt transfer the verification below
		// must still catch — not a number to quietly adopt.
		if approximate {
			if size, complete := repoFileMeasured(dest, f.Size, true); complete {
				estimate.correct(index, size)
				done.Add(size)
				continue
			}
		}
		done.Add(f.Size)
	}
	manifest := estimate.Manifest()
	if present, message := repoFilesPresent(absTarget, manifest, false); !present {
		fail(fmt.Errorf("download verification failed: %s", message), pinnedRevision, estimate.Total())
		return
	}
	if _, err := validateModelDir(absTarget); err != nil {
		fail(fmt.Errorf("downloaded repository is not a model: %w", err), pinnedRevision, estimate.Total())
		return
	}
	measured, err := writeCompletionMarker(absTarget, mf, manifest)
	if err != nil {
		fail(fmt.Errorf("write completion marker: %w", err), pinnedRevision, estimate.Total())
		return
	}
	if err := installStagedModel(absTarget, finalTarget, mf); err != nil {
		fail(err, pinnedRevision, estimate.Total())
		return
	}
	report(proto.ModelFileStatus{
		Key: mf.Key, State: proto.MFPresent,
		BytesTotal: measured, BytesDone: measured, Path: finalTarget,
		Revision:    pinnedRevision,
		Acquisition: proto.ModelAcquireDownload,
	})
}

// selectRepoSubfolder selects one immutable repository subtree while preserving
// every repository-relative path. Engines still receive the normal repository
// root and remain responsible for interpreting its internal layout.
func selectRepoSubfolder(files []modelrepo.File, subfolder string) ([]modelrepo.File, error) {
	subfolder, err := modelrepo.NormalizeSubfolder(subfolder)
	if err != nil {
		return nil, err
	}
	if subfolder == "" {
		return files, nil
	}
	selected := modelrepo.FilesUnderSubfolder(files, subfolder)
	if len(selected) == 0 {
		return nil, fmt.Errorf("repository contains no files under %q", subfolder)
	}
	return selected, nil
}

func normalizedRevision(source, revision string) string {
	if strings.TrimSpace(revision) == "" && source != modelrepo.SourceMS {
		return "main"
	}
	return strings.TrimSpace(revision)
}

func validateRepoManifest(files []modelrepo.File) (int64, error) {
	if len(files) == 0 {
		return 0, fmt.Errorf("repository contains no files")
	}
	seen := make(map[string]struct{}, len(files))
	var total int64
	pinnedRevision := ""
	for _, file := range files {
		clean := filepath.Clean(file.Path)
		if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return 0, fmt.Errorf("unsafe file path %q", file.Path)
		}
		if clean == modelCompleteMarker {
			return 0, fmt.Errorf("repository file conflicts with reserved marker %q", modelCompleteMarker)
		}
		if file.Size < 0 {
			return 0, fmt.Errorf("file %q has a negative size", file.Path)
		}
		if _, ok := seen[clean]; ok {
			return 0, fmt.Errorf("duplicate file path %q", file.Path)
		}
		seen[clean] = struct{}{}
		if revision := strings.TrimSpace(file.Revision); revision != "" {
			if pinnedRevision != "" && pinnedRevision != revision {
				return 0, fmt.Errorf("repository files resolve to multiple revisions %q and %q", pinnedRevision, revision)
			}
			pinnedRevision = revision
		}
		total += file.Size
		if total < 0 {
			return 0, fmt.Errorf("repository size overflow")
		}
	}
	return total, nil
}

func modelRepoDestination(root, name string) (string, error) {
	clean := filepath.Clean(name)
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe repository file path %q", name)
	}
	return filepath.Join(root, clean), nil
}

// repoFilesPresent reports whether every file of a repository is on disk.
//
// approximate loosens only the size comparison, and only for a listing whose
// sizes are display values: such a size never equals the file's real length,
// so holding a cache to it would re-download a complete repository every time.
// A completion marker records measured sizes, so the marker check always
// compares exactly.
func repoFilesPresent(root string, files []modelrepo.File, approximate bool) (bool, string) {
	for _, file := range files {
		path, err := modelRepoDestination(root, file.Path)
		if err != nil {
			return false, err.Error()
		}
		info, err := os.Stat(path)
		if err != nil {
			return false, fmt.Sprintf("%s: %v", file.Path, err)
		}
		if !info.Mode().IsRegular() {
			return false, fmt.Sprintf("%s is not a regular file", file.Path)
		}
		if approximate {
			if info.Size() <= 0 {
				return false, fmt.Sprintf("%s is empty", file.Path)
			}
			continue
		}
		if info.Size() != file.Size {
			return false, fmt.Sprintf("%s has %d bytes, expected %d", file.Path, info.Size(), file.Size)
		}
	}
	return true, ""
}

// failModelFile reports a task that cannot run at all.
func (m *nodeModels) failModelFile(mf proto.ModelFileTask, err error) {
	m.reportModelFile(proto.ModelFileStatus{Key: mf.Key, State: proto.MFFailed, Acquisition: mf.Acquisition, TransferID: mf.TransferID, Message: err.Error()})
}

func (m *nodeModels) isDownloading(key string) bool {
	m.dlMu.Lock()
	defer m.dlMu.Unlock()
	return m.downloading[key] != nil
}

var completionOnDiskForTask = (*nodeModels).completionOnDisk

// completionOnDisk reports whether dir holds a complete public download of the
// task's model, with the marker that says so. The read goes through the
// storage's guard, so a hung share costs one blocked goroutine per directory
// and surfaces as storagemount.ErrUnresponsive.
func (m *nodeModels) completionOnDisk(mf proto.ModelFileTask, dir string) (modelCompletion, int64, bool, error) {
	var (
		marker modelCompletion
		size   int64
		ok     bool
	)
	s := m.deps.storage()
	err := s.do(mf.StorageID, "marker/"+dir, s.limits().marker, func() error {
		marker, size, ok = validatedMarker(dir, mf)
		return nil
	})
	if err != nil {
		return modelCompletion{}, 0, false, err
	}
	return marker, size, ok, nil
}
