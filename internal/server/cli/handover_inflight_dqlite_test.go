//go:build linux && dqlite && hamatrix

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
	"gpuworks.ai/gpuworks/internal/testenv/apiwire"
	"gpuworks.ai/gpuworks/test/ocifixture"
)

// inflightRetries bounds the operator's retries of one piece of in-flight
// work. Each is spent only after the work ended retryable. One retry must
// complete it; a further one is allowed only when the leadership changed
// again since the previous retry (a loaded host can elect more than once),
// which can cut a retry off the way it cut the first attempt
// (retryAllowed).
const inflightRetries = 3

// retryAllowed reports whether the operator may retry work it has retried
// retries times, the last at lastRetry.
func (c *handoverCluster) retryAllowed(retries int, lastRetry time.Time) error {
	switch {
	case retries == 0:
		return nil
	case retries >= inflightRetries:
		return fmt.Errorf("after %d retries", retries)
	case !c.leaderChangedSince(lastRetry):
		return fmt.Errorf("after a retry with no leader change since")
	}
	return nil
}

// recentRead is how recent the last answered read must be for a copy that
// did not land to be reported as such, rather than as a cluster that stopped
// answering.
const recentRead = 30 * time.Second

// inflight is work a scenario starts just before the event and checks after
// it: begin starts it and returns the check.
type inflight struct {
	row string
	// events are the events the work runs under, by key (the name's first
	// word); none means every event.
	events []string
	begin  func(t *testing.T) func(t *testing.T) error
}

// inflightWork is the work started before each event.
func (c *handoverCluster) inflightWork() []inflight {
	return []inflight{
		// The scheduled order waits up to two minutes for its minute to
		// come, so it begins first, and its engine holds the sleep long
		// enough (scheduledHeld) for the work after it to begin. Every row
		// whose work can end on its own is checked to be still in flight
		// just before the event (arm).
		// An endless evaluation, started first since it waits to run; the
		// events of its cells only, as its load slows the rest.
		{row: "K1", events: []string{"E9", "E10", "E10m", "E15"}, begin: c.benchmarkAcrossTheEvent},
		{row: "C3 schedule", begin: c.scheduledAcrossTheEvent},
		{row: "C7", begin: c.modelSyncAcrossTheEvent},
		{row: "C8", begin: c.imageSyncAcrossTheEvent},
		{row: "C6", begin: c.downloadAcrossTheEvent},
		{row: "C10", begin: c.storageAcrossTheEvent},
		// The node file downloads of GWKS-645, after a planned or an
		// unplanned lead move.
		{row: "D3", events: []string{"E4t", "E4"}, begin: c.downloadsAfterTheEvent},
		{row: "C3 in flight", begin: c.sleepAcrossTheEvent},
		// The minute's card time sample the leader's term takes (metering).
		{row: "M1", begin: c.meteringAcrossTheEvent},
		// The debug session the leader's term holds (debug_session).
		{row: "T1", begin: c.debugSessionAcrossTheEvent},
		// Expired cluster admission release on the new leader (cluster_admission_release).
		{row: "A1", begin: c.admissionReleaseAcrossTheEvent},
		// The rent's answer is held for createHeld only, so it begins
		// last, and its in-flight check runs first.
		{row: "C12", begin: c.rentAcrossTheEvent},
	}
}

// steady is the fleet between events: the watched deployment at one
// replica (observe adds the extra deployments).
func (c *handoverCluster) steady() map[uint]int {
	if c.watched == 0 {
		return map[uint]int{}
	}
	return map[uint]int{c.watched: 1}
}

// notStartedGrace is how long after its request was accepted a transfer
// may have no state of its own yet and still count as in flight.
const notStartedGrace = 5 * time.Second

// transferInFlight reports whether a transfer whose request was accepted at
// accepted is still running: its state is one of active, or it has no state
// yet and the request was accepted moments ago. Every other state (present,
// failed, canceled, out of disk space, ...) is an end.
func transferInFlight(state string, accepted time.Time, active ...string) error {
	switch {
	case slices.Contains(active, state):
		return nil
	case (state == "" || state == store.ImageStateAbsent) && time.Since(accepted) < notStartedGrace:
		return nil
	case state == "" || state == store.ImageStateAbsent:
		return fmt.Errorf("it has not started %s after its request was accepted", time.Since(accepted).Round(time.Second))
	}
	return fmt.Errorf("it had already ended (%s)", state)
}

// arm registers a row's check that its work is still in flight, run just
// before the event (handover); a row whose work already ended then fails,
// since the event did not cut it.
func (c *handoverCluster) arm(row string, inFlight func() (string, error)) {
	c.armed = append(c.armed, armedRow{row: row, inFlight: inFlight})
}

// armedRow is one row's check that its work is still in flight.
type armedRow struct {
	row string
	// inFlight reports what it saw of the work, or why it is not in flight.
	inFlight func() (string, error)
}

// stillInFlight runs the armed checks just before the event, the row that
// began last first: its work has the shortest hold.
func (c *handoverCluster) stillInFlight(t *testing.T) {
	t.Helper()
	for i := len(c.armed) - 1; i >= 0; i-- {
		seen, err := c.armed[i].inFlight()
		if err != nil {
			c.notInFlight[c.armed[i].row] = err
			t.Logf("%s: not in flight just before the event: %v", c.armed[i].row, err)
			continue
		}
		t.Logf("%s: in flight just before the event: %s", c.armed[i].row, seen)
	}
}

// inflightRows are the rows of the work inflightWork starts.
func inflightRows(c *handoverCluster) []string {
	var rows []string
	for _, w := range c.inflightWork() {
		rows = append(rows, w.row)
	}
	return rows
}

// copyBytes is the size of the archive the image copy streams between nodes.
const copyBytes = 240 << 10

// imageSyncAcrossTheEvent seeds an image on the first node from an archive
// site and starts copying it to the second at a rate that keeps the copy
// going through the event; the check requires the second node to end with
// the image, from the first node and not from the site.
func (c *handoverCluster) imageSyncAcrossTheEvent(t *testing.T) func(t *testing.T) error {
	t.Helper()
	src, dst := c.agents[0], c.agents[1]
	ref := fmt.Sprintf("gpustack/handover-runner:cuda13.0-vllm0.25.%d", time.Now().UnixNano()%1000000)
	for _, a := range c.agents {
		a.driver.InjectMissingImage(ref)
	}
	archive, err := ocifixture.DockerSaveArchive(ocifixture.DockerSaveOptions{RepoTags: []string{ref}, LayerBytes: 96 << 10})
	if err != nil {
		t.Fatal(err)
	}
	site, server := ocifixture.StartArchiveServer(archive)
	t.Cleanup(server.Close)
	url := server.URL + "/image.tar"
	c.api(t, http.MethodPost, "/api/v1/images/import", map[string]any{"series": []map[string]any{{
		"name": "handover-runner", "engine": "vllm", "purpose": "inference", "source": "custom",
		"versions": []map[string]any{{"image_ref": ref, "source": "custom", "arch": "multi", "command_mode": "manual", "registry_sources": []string{url}}},
	}}}, 0, nil)
	version := c.imageVersion(t, ref)
	path := func(node string) string { return fmt.Sprintf("/api/v1/images/%d/nodes/%s/sync", version, node) }
	c.api(t, http.MethodPost, path(src.uuid), map[string]any{"source": "url", "archive_url": url}, http.StatusAccepted, nil)
	c.eventually(t, "the image seeded on "+src.name, 2*time.Minute, func() bool {
		state, err := c.imageState(ref, src.uuid)
		return err == nil && state == "present"
	})
	gets := func() int {
		n := 0
		for _, request := range site.Requests() {
			if strings.HasPrefix(request, "GET /image.tar") && !strings.Contains(request, "bytes=") {
				n++
			}
		}
		return n
	}
	seeded := gets()
	// The source's saved archive is copyBytes long, so at 2 KiB/s the copy
	// runs about two minutes: through the work begun after it and the event.
	src.driver.InjectSavedImageSize(copyBytes)
	c.api(t, http.MethodPost, path(dst.uuid), map[string]any{"source_node": src.uuid, "rate_limit_kib_s": 2}, http.StatusAccepted, nil)
	accepted := time.Now()
	c.arm("C8", func() (string, error) {
		state, err := c.imageState(ref, dst.uuid)
		if err != nil {
			return "", fmt.Errorf("read the image copy to %s: %w", dst.name, err)
		}
		if err := transferInFlight(state, accepted, store.ImageStatePulling, store.ImageStateSyncing); err != nil {
			return "", fmt.Errorf("the image copy to %s: %w", dst.name, err)
		}
		return fmt.Sprintf("the image copy to %s is %q", dst.name, state), nil
	})
	return func(t *testing.T) error {
		retries := 0
		var lastRetry, lastRead time.Time
		var last string
		var readErr error
		for deadline := time.Now().Add(4 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			state, err := c.imageState(ref, dst.uuid)
			if err != nil {
				// An unanswered read keeps the last state read.
				readErr = err
				continue
			}
			last, lastRead = state, time.Now()
			switch state {
			case "present":
				if got := gets(); got != seeded {
					return fmt.Errorf("the copy to %s came from the archive site (%d GETs after seeding %d)", dst.name, got, seeded)
				}
				return nil
			case "failed":
				if err := c.retryAllowed(retries, lastRetry); err != nil {
					return fmt.Errorf("the image copy to %s failed %v", dst.name, err)
				}
				t.Logf("C8: the copy cut off by a leadership change failed; retrying from %s", src.name)
				lastRetry = time.Now()
				if err := c.retryUnavailable(http.MethodPost, path(dst.uuid), map[string]any{"source_node": src.uuid}, http.StatusAccepted, nil, time.Minute); err != nil {
					return fmt.Errorf("retry the image copy: %w", err)
				}
				retries++
			}
		}
		if time.Since(lastRead) > recentRead {
			return fmt.Errorf("the image copy to %s: the cluster stopped answering, last read %s ago (%q): %v", dst.name, time.Since(lastRead).Round(time.Second), last, readErr)
		}
		return fmt.Errorf("the image copy to %s did not land within 4 minutes: %s", dst.name, last)
	}
}

// imageVersion is the catalog id of the image version ref.
func (c *handoverCluster) imageVersion(t *testing.T, ref string) uint {
	t.Helper()
	var id uint
	c.eventually(t, "image "+ref+" in the catalog", time.Minute, func() bool {
		var raw json.RawMessage
		if c.try(http.MethodGet, "/api/v1/images/versions", nil, http.StatusOK, &raw) != nil {
			return false
		}
		var listed []struct {
			ID       uint   `json:"id"`
			ImageRef string `json:"image_ref"`
		}
		if apiwire.UnmarshalList(raw, &listed) != nil {
			return false
		}
		for _, v := range listed {
			if v.ImageRef == ref {
				id = v.ID
				return true
			}
		}
		return false
	})
	return id
}

// imageState is node's row state for image ref, "" when it has none; an
// error when the cluster did not answer.
func (c *handoverCluster) imageState(ref, node string) (string, error) {
	var raw json.RawMessage
	if err := c.try(http.MethodGet, "/api/v1/images/versions", nil, http.StatusOK, &raw); err != nil {
		return "", err
	}
	var listed []struct {
		SeriesID uint   `json:"series_id"`
		ImageRef string `json:"image_ref"`
	}
	if err := apiwire.UnmarshalList(raw, &listed); err != nil {
		return "", err
	}
	for _, v := range listed {
		if v.ImageRef != ref {
			continue
		}
		var series struct {
			Versions []struct {
				ImageRef string `json:"image_ref"`
				Nodes    []struct {
					NodeUUID string `json:"node_uuid"`
					State    string `json:"state"`
				} `json:"nodes"`
			} `json:"versions"`
		}
		if err := c.try(http.MethodGet, fmt.Sprintf("/api/v1/images/%d", v.SeriesID), nil, http.StatusOK, &series); err != nil {
			return "", err
		}
		for _, detailed := range series.Versions {
			if detailed.ImageRef != ref {
				continue
			}
			for _, n := range detailed.Nodes {
				if n.NodeUUID == node {
					return n.State, nil
				}
			}
		}
	}
	return "", nil
}

// slowHub is a mirror in front of a fake model hub that sends file bodies at
// about rate bytes a second, so a download spans a leadership change.
func slowHub(t *testing.T, upstream string, rate int) string {
	t.Helper()
	target, err := neturl.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied := *r.URL
		proxied.Scheme, proxied.Host = target.Scheme, target.Host
		request, err := http.NewRequestWithContext(r.Context(), r.Method, proxied.String(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		request.Header = r.Header.Clone()
		request.Host = target.Host
		response, err := http.DefaultTransport.RoundTrip(request)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for key, values := range response.Header {
			w.Header()[key] = values
		}
		w.WriteHeader(response.StatusCode)
		chunk := make([]byte, rate/10)
		for {
			n, err := response.Body.Read(chunk)
			if n > 0 {
				if _, werr := w.Write(chunk[:n]); werr != nil {
					return
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				time.Sleep(100 * time.Millisecond)
			}
			if err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// downloadAcrossTheEvent starts a public download of a model to the second
// node through a slow site rule; the check requires the model present on the
// node with every byte the hub serves.
func (c *handoverCluster) downloadAcrossTheEvent(t *testing.T) func(t *testing.T) error {
	t.Helper()
	dst := c.agents[1]
	c.hubOnce.Do(func() {
		c.hub = testenv.FakeModelHub(c.root)
		mirror := slowHub(c.root, c.hub.Endpoint, 512<<10)
		c.api(t, http.MethodPost, "/api/v1/pull/source-rules", map[string]any{"match": "https://huggingface.co", "endpoints": []string{mirror}, "allow_upstream": false}, http.StatusCreated, nil)
		var model struct {
			ID uint `json:"id"`
		}
		c.api(t, http.MethodPost, "/api/v1/models", map[string]any{
			"source": "huggingface", "source_id": c.hub.Repo, "revision": c.hub.Revision, "browser_metadata": true,
			"name":         "handover-download",
			"config_raw":   `{"model_type":"qwen3","num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`,
			"weight_bytes": 4096,
		}, http.StatusCreated, &model)
		c.hubModel = model.ID
	})
	if c.hubModel == 0 {
		t.Fatal("the model to download has no id")
	}
	model := struct{ ID uint }{c.hubModel}
	// A repository is one model: a second event reuses it, so its earlier
	// copy is removed first and the download starts from nothing.
	evict := fmt.Sprintf("/api/v1/models/%d/nodes/%s", model.ID, dst.uuid)
	// Removing a copy that is not there succeeds too.
	if err := c.retrySetup(t.Logf, http.MethodDelete, evict, nil, 0, nil, time.Minute); err != nil {
		t.Fatalf("remove the earlier copy on %s: %v", dst.name, err)
	}
	c.eventually(t, "the earlier copy on "+dst.name+" gone", 2*time.Minute, func() bool {
		var got struct {
			Nodes []struct {
				NodeUUID string `json:"node_uuid"`
			} `json:"nodes"`
		}
		if c.try(http.MethodGet, fmt.Sprintf("/api/v1/models/%d", model.ID), nil, http.StatusOK, &got) != nil {
			return false
		}
		for _, n := range got.Nodes {
			if n.NodeUUID == dst.uuid {
				return false
			}
		}
		return true
	})
	c.api(t, http.MethodPost, fmt.Sprintf("/api/v1/models/%d/download", model.ID), map[string]any{"node_uuid": dst.uuid}, http.StatusAccepted, nil)
	started := time.Now()
	c.arm("C6", func() (string, error) {
		var got struct {
			Nodes []struct {
				NodeUUID string `json:"node_uuid"`
				State    string `json:"state"`
			} `json:"nodes"`
		}
		if err := c.try(http.MethodGet, fmt.Sprintf("/api/v1/models/%d", model.ID), nil, http.StatusOK, &got); err != nil {
			return "", fmt.Errorf("read the download to %s: %w", dst.name, err)
		}
		state := ""
		for _, n := range got.Nodes {
			if n.NodeUUID == dst.uuid {
				state = n.State
			}
		}
		if err := transferInFlight(state, started, proto.MFPending, proto.MFDownloading, proto.MFSyncing); err != nil {
			return "", fmt.Errorf("the download to %s: %w", dst.name, err)
		}
		return fmt.Sprintf("the download to %s is %q", dst.name, state), nil
	})
	return func(t *testing.T) error {
		var last string
		for deadline := time.Now().Add(5 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			var got struct {
				Nodes []struct {
					NodeUUID string `json:"node_uuid"`
					State    string `json:"state"`
					Path     string `json:"path"`
					Message  string `json:"message"`
				} `json:"nodes"`
			}
			if err := c.try(http.MethodGet, fmt.Sprintf("/api/v1/models/%d", model.ID), nil, http.StatusOK, &got); err != nil {
				last = err.Error()
				continue
			}
			for _, n := range got.Nodes {
				if n.NodeUUID != dst.uuid {
					continue
				}
				last = fmt.Sprintf("%s %q", n.State, n.Message)
				switch n.State {
				case "present":
					t.Logf("C6: the download landed %s after it started", time.Since(started).Round(time.Second))
					return sameFilesAsHub(c.hub, n.Path)
				case "failed", "canceled":
					return fmt.Errorf("the download to %s ended %s", dst.name, last)
				}
			}
		}
		return fmt.Errorf("the download to %s did not land within 5 minutes: %s", dst.name, last)
	}
}

// sameFilesAsHub checks that dir holds every file the hub's repository lists,
// each with the listed size.
func sameFilesAsHub(hub *testenv.ModelHub, dir string) error {
	resp, err := http.Get(hub.Endpoint + "/api/models/" + hub.Repo + "/tree/main")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var listed []struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		return err
	}
	for _, f := range listed {
		info, err := os.Stat(filepath.Join(dir, f.Path))
		if err != nil {
			return fmt.Errorf("the downloaded model lacks %s: %w", f.Path, err)
		}
		if info.Size() != f.Size {
			return fmt.Errorf("the downloaded %s holds %d bytes, the hub %d", f.Path, info.Size(), f.Size)
		}
	}
	return nil
}
