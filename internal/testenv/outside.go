package testenv

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/distribution"
)

// releaseChannelHost is where the harness server's edition is published as
// far as the server knows: a name under the reserved .test domain, which
// nothing resolves. Requests for it never leave the process (Outside).
const releaseChannelHost = "release-channel.gpuworks.test"

// Outside is everything a harness server may ask outside the installation
// of its own accord: its transport for the distribution channel (update
// checks, notices, catalog updates), the usage report and the community
// image browser (app.Config.OutsideTransport).
//
// It serves the edition's channel itself, the way an object store's public
// endpoint does: a signed index per published channel and the files the
// index lists with range support, a 404 with the store's XML error document for a key
// nobody published. Every request for any other host is refused and
// recorded, and fails the test when the harness is torn down: a test server
// asks nothing outside the machine, and one that tries is found by its
// address, not by a network that happened to be down.
type Outside struct {
	key ed25519.PrivateKey
	pub ed25519.PublicKey

	mu        sync.Mutex
	objects   map[string][]byte
	indexes   map[string]distribution.Index
	requested []string
	refused   []string
}

func newOutside() (*Outside, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	o := &Outside{key: key, pub: pub, objects: map[string][]byte{}, indexes: map[string]distribution.Index{}}
	// One release per channel, for this platform, as a publisher's pipeline
	// leaves it: the server a harness runs is a development build, so the
	// channel always has something newer to offer.
	for _, channel := range distribution.Channels {
		id := "testenv-" + channel + "-0001"
		file := o.put("releases/"+id+"/gpuworks-"+id+"-"+runtime.GOOS+"-"+runtime.GOARCH+".tar.gz", []byte("archive "+id))
		o.indexes[channel] = distribution.Index{
			Schema: distribution.IndexSchema, Channel: channel, PublishedAt: time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC),
			Server: distribution.ServerRelease{ReleaseID: id, Commit: "c0ffee", BuiltAt: "2026-10-11T00:00:00Z",
				Files: []distribution.ReleaseFile{{OS: runtime.GOOS, Arch: runtime.GOARCH, File: file}}},
		}
		if err := o.sign(channel); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// Profile is the distribution profile of a server that reads this channel:
// the community edition, published at the harness's source and signed with
// its key.
func (o *Outside) Profile() distribution.Profile {
	return distribution.Profile{Edition: distribution.EditionCommunity, Sources: []string{o.Source()}, Keys: distribution.Keys{"testenv": o.pub}}
}

// Source is the channel's base URL, as the server reports it.
func (o *Outside) Source() string { return "https://" + releaseChannelHost }

// put stores an object and describes it as an index lists it.
func (o *Outside) put(key string, data []byte) distribution.File {
	sum := sha256.Sum256(data)
	o.mu.Lock()
	o.objects[key] = data
	o.mu.Unlock()
	return distribution.File{Path: key, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
}

// sign publishes the channel's index as it stands.
func (o *Outside) sign(channel string) error {
	o.mu.Lock()
	payload, err := json.Marshal(o.indexes[channel])
	o.mu.Unlock()
	if err != nil {
		return err
	}
	envelope, err := distribution.Seal(payload, "testenv", o.key)
	if err != nil {
		return err
	}
	o.mu.Lock()
	o.objects[channel+"/index.json"] = envelope
	o.mu.Unlock()
	return nil
}

// PublishImageCatalog lists data as the image catalog of every channel,
// under its catalog_version.
func (o *Outside) PublishImageCatalog(t testing.TB, data []byte) {
	t.Helper()
	var probe struct {
		CatalogVersion string `json:"catalog_version"`
	}
	if err := json.Unmarshal(data, &probe); err != nil || probe.CatalogVersion == "" {
		t.Fatalf("an image catalog names its catalog_version: %v", err)
	}
	sum := sha256.Sum256(data)
	file := o.put("catalog/images/"+hex.EncodeToString(sum[:])+".json", data)
	for _, channel := range distribution.Channels {
		o.mu.Lock()
		index := o.indexes[channel]
		index.ImageCatalog = &distribution.CatalogFile{Version: probe.CatalogVersion, File: file}
		o.indexes[channel] = index
		o.mu.Unlock()
		if err := o.sign(channel); err != nil {
			t.Fatal(err)
		}
	}
}

// Requested is the path of every request the channel served or answered
// 404, in order.
func (o *Outside) Requested() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.requested...)
}

// Refused is every request for another host, "METHOD URL", sorted.
func (o *Outside) Refused() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := append([]string(nil), o.refused...)
	sort.Strings(out)
	return out
}

// RoundTrip serves the channel and refuses everything else.
func (o *Outside) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != releaseChannelHost {
		asked := req.Method + " " + req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
		o.mu.Lock()
		o.refused = append(o.refused, asked)
		o.mu.Unlock()
		return nil, fmt.Errorf("testenv: the harness server asked %s; a test server asks nothing outside the machine", asked)
	}
	key := strings.TrimPrefix(req.URL.Path, "/")
	o.mu.Lock()
	o.requested = append(o.requested, key)
	body, ok := o.objects[key]
	o.mu.Unlock()
	rec := httptest.NewRecorder()
	switch {
	case req.Method != http.MethodGet && req.Method != http.MethodHead:
		rec.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = rec.WriteString(`<Error><Code>MethodNotAllowed</Code></Error>`)
	case !ok:
		rec.WriteHeader(http.StatusNotFound)
		_, _ = rec.WriteString(`<Error><Code>NoSuchKey</Code></Error>`)
	default:
		http.ServeContent(rec, req, key, time.Unix(0, 0), strings.NewReader(string(body)))
	}
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// check fails t for every request the server made outside the machine.
func (o *Outside) check(t testing.TB) {
	t.Helper()
	if refused := o.Refused(); len(refused) > 0 {
		t.Errorf("the harness server asked outside the machine %d time(s), refused:\n  %s", len(refused), strings.Join(refused, "\n  "))
	}
}
