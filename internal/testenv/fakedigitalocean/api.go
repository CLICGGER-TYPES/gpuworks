package fakedigitalocean

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// api is the fake DigitalOcean account: droplets, SSH keys and the size
// catalog in memory, behind the API's authentication, paging, validation
// and error shape ({"id","message","request_id"}).
type api struct {
	token        string
	settle       time.Duration
	dropletLimit int
	now          func() time.Time

	mu       sync.Mutex
	droplets []*droplet
	keys     []map[string]any
	nextID   int64
	faults   []Fault
	// created counts the droplets ever created by name, deleted ones too.
	created map[string]int

	// The request log has a lock of its own: it is written after a request
	// released mu.
	logMu    sync.Mutex
	requests []Request
}

// Request is one API request the account answered (the fake's own
// /_fake/ endpoint aside).
type Request struct {
	Method string
	Path   string
	Status int
	At     time.Time // by Options.Now, when it arrived
}

// Fault is an answer forced on the next matching requests, for exercising
// rate limits and outages: queued with Server.QueueFault in process, or
// with POST /_fake/faults from outside.
type Fault struct {
	Method     string `json:"method,omitempty"` // empty: any
	Path       string `json:"path,omitempty"`   // prefix; empty: any
	Status     int    `json:"status"`
	Count      int    `json:"count"`
	RetryAfter string `json:"retry_after,omitempty"`
}

func newAPI(opts Options) *api {
	return &api{token: opts.Token, settle: opts.Settle, dropletLimit: opts.DropletLimit, now: opts.Now, nextID: 520000000, created: map[string]int{}}
}

func requestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func apiError(w http.ResponseWriter, status int, id, message string) {
	reply(w, status, map[string]any{"id": id, "message": message, "request_id": requestID()})
}

func notFound(w http.ResponseWriter) {
	apiError(w, http.StatusNotFound, "not_found", "The resource you were accessing could not be found.")
}

func unprocessable(w http.ResponseWriter, message string) {
	apiError(w, http.StatusUnprocessableEntity, "unprocessable_entity", message)
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/_fake/") {
		a.control(w, r)
		return
	}
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	at := a.now()
	defer func() {
		a.logMu.Lock()
		a.requests = append(a.requests, Request{Method: r.Method, Path: r.URL.Path, Status: rec.status, At: at})
		a.logMu.Unlock()
	}()
	a.serve(rec, r)
}

// statusRecorder keeps the status a request was answered with.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(status int) {
	if !s.wrote {
		s.status, s.wrote = status, true
	}
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(p)
}

func (a *api) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Ratelimit-Limit", "5000")
	w.Header().Set("Ratelimit-Remaining", "4999")
	w.Header().Set("Ratelimit-Reset", strconv.FormatInt(a.now().Add(time.Minute).Unix(), 10))
	if r.Header.Get("Authorization") != "Bearer "+a.token {
		apiError(w, http.StatusUnauthorized, "Unauthorized", "Unable to authenticate you")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.forced(w, r) {
		return
	}
	now := a.now()
	for _, d := range a.droplets {
		d.settle(now)
	}
	var body map[string]any
	if r.Method == http.MethodPost {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err := json.Unmarshal(raw, &body); err != nil {
			apiError(w, http.StatusBadRequest, "bad_request", "unexpected end of JSON input or malformed JSON")
			return
		}
	}
	segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v2/account":
		reply(w, http.StatusOK, map[string]any{"account": map[string]any{
			"droplet_limit": a.dropletLimit, "floating_ip_limit": 3, "volume_limit": 100, "email": "fake-account@example.com",
			"uuid": "0f7d1b2a-6c0e-4b9e-9a51-3c1c2f8a0b11", "email_verified": true, "status": "active", "status_message": "",
		}})
	case r.Method == http.MethodGet && r.URL.Path == "/v2/droplets":
		a.listDroplets(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/v2/droplets":
		a.createDroplet(w, body)
	case len(segs) == 3 && segs[1] == "droplets" && r.Method == http.MethodGet:
		if d := a.droplet(segs[2]); d != nil {
			reply(w, http.StatusOK, map[string]any{"droplet": d.json()})
		} else {
			notFound(w)
		}
	case len(segs) == 3 && segs[1] == "droplets" && r.Method == http.MethodDelete:
		a.deleteDroplet(w, segs[2])
	case len(segs) == 4 && segs[1] == "droplets" && segs[3] == "actions" && r.Method == http.MethodPost:
		a.dropletAction(w, segs[2], body)
	case r.Method == http.MethodGet && r.URL.Path == "/v2/sizes":
		items := make([]map[string]any, 0, len(catalog))
		for _, s := range catalog {
			items = append(items, s.json())
		}
		list(w, r, "sizes", items)
	case r.Method == http.MethodGet && r.URL.Path == "/v2/account/keys":
		list(w, r, "ssh_keys", a.keys)
	case r.Method == http.MethodPost && r.URL.Path == "/v2/account/keys":
		a.createKey(w, body)
	case r.Method == http.MethodGet && r.URL.Path == "/v2/kubernetes/clusters":
		list(w, r, "kubernetes_clusters", nil)
	default:
		notFound(w)
	}
}

// list answers one page of a collection: per_page defaults to 20 and is at
// most 200, links.pages names the neighbours, meta.total counts them all.
func list(w http.ResponseWriter, r *http.Request, key string, items []map[string]any) {
	q := r.URL.Query()
	perPage, page := 20, 1
	if raw := q.Get("per_page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			apiError(w, http.StatusBadRequest, "bad_request", "per_page must be a positive integer")
			return
		}
		perPage = min(n, 200)
	}
	if raw := q.Get("page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			apiError(w, http.StatusBadRequest, "bad_request", "page must be a positive integer")
			return
		}
		page = n
	}
	start := min((page-1)*perPage, len(items))
	end := min(page*perPage, len(items))
	pageItems := items[start:end]
	if pageItems == nil {
		pageItems = []map[string]any{}
	}
	link := func(n int) string {
		v := url.Values{}
		for k, vs := range q {
			v[k] = vs
		}
		v.Set("page", strconv.Itoa(n))
		v.Set("per_page", strconv.Itoa(perPage))
		return "https://api.digitalocean.com" + r.URL.Path + "?" + v.Encode()
	}
	pages := map[string]any{}
	if last := (len(items) + perPage - 1) / perPage; page < last {
		pages["next"], pages["last"] = link(page+1), link(last)
	}
	if page > 1 {
		pages["first"], pages["prev"] = link(1), link(page-1)
	}
	links := map[string]any{}
	if len(pages) > 0 {
		links["pages"] = pages
	}
	reply(w, http.StatusOK, map[string]any{key: pageItems, "links": links, "meta": map[string]any{"total": len(items)}})
}

// listDroplets answers GET /v2/droplets: only non-GPU droplets by default or
// with type=droplets, only GPU ones with type=gpus. type can not be combined
// with tag_name; the API does not document how it refuses that or an unknown
// type, the fake answers 400.
func (a *api) listDroplets(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tag, kind := q.Get("tag_name"), q.Get("type")
	if q.Has("type") && kind != "droplets" && kind != "gpus" {
		apiError(w, http.StatusBadRequest, "bad_request", "type must be droplets or gpus")
		return
	}
	if q.Has("type") && q.Has("tag_name") {
		apiError(w, http.StatusBadRequest, "bad_request", "type can not be combined with tag_name")
		return
	}
	items := []map[string]any{}
	for _, d := range a.droplets {
		if (d.Size.GPU != nil) == (kind == "gpus") && (tag == "" || contains(d.Tags, tag)) {
			items = append(items, d.json())
		}
	}
	list(w, r, "droplets", items)
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func (a *api) droplet(id string) *droplet {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return nil
	}
	for _, d := range a.droplets {
		if d.ID == n {
			return d
		}
	}
	return nil
}

var hostname = regexp.MustCompile(`^[a-zA-Z0-9.-]+$`)

// createDroplet validates as the API does and answers 202 with the droplet
// in status "new", without addresses yet.
func (a *api) createDroplet(w http.ResponseWriter, body map[string]any) {
	str := func(k string) string { s, _ := body[k].(string); return strings.TrimSpace(s) }
	name, region, slug := str("name"), str("region"), str("size")
	// An image is a slug or a numeric id, as a JSON number or a string.
	image := imageSlug(body["image"])
	switch {
	case name == "":
		unprocessable(w, "You specified an invalid name for Droplet creation.")
		return
	case !hostname.MatchString(name):
		unprocessable(w, "Only valid hostname characters are allowed. (a-z, A-Z, 0-9, . and -)")
		return
	case regions[region] == "":
		unprocessable(w, "You specified an invalid region for Droplet creation.")
		return
	case image == "":
		unprocessable(w, "You specified an invalid image for Droplet creation.")
		return
	}
	s := findSize(slug)
	if s == nil {
		unprocessable(w, "You specified an invalid size for Droplet creation.")
		return
	}
	if !s.inRegion(region) {
		unprocessable(w, "Size is not available in this region.")
		return
	}
	var keyIDs []int64
	if refs, ok := body["ssh_keys"].([]any); ok {
		for _, ref := range refs {
			id, ok := a.keyID(ref)
			if !ok {
				unprocessable(w, "You specified an invalid SSH Key.")
				return
			}
			keyIDs = append(keyIDs, id)
		}
	}
	if len(a.droplets) >= a.dropletLimit {
		unprocessable(w, "creating this/these droplet(s) will exceed your droplet limit")
		return
	}
	var tags []string
	if raw, ok := body["tags"].([]any); ok {
		for _, t := range raw {
			if s, ok := t.(string); ok {
				tags = append(tags, s)
			}
		}
	}
	a.nextID++
	now := a.now()
	public, private := addressFor(a.nextID)
	d := &droplet{ID: a.nextID, Name: name, Status: "new", Size: s, Region: region, Image: image, Tags: tags,
		SSHKeys: keyIDs, Created: now, PublicIP: public, PrivateIP: private, next: "active", settleAt: now.Add(a.settle)}
	a.droplets = append(a.droplets, d)
	a.created[name]++
	a.nextID++
	reply(w, http.StatusAccepted, map[string]any{"droplet": d.json(), "links": map[string]any{"actions": []any{
		map[string]any{"id": a.nextID, "rel": "create", "href": fmt.Sprintf("https://api.digitalocean.com/v2/actions/%d", a.nextID)},
	}}})
}

// imageSlug resolves a create's image, by slug or id, to a known slug; ""
// when it names no image the account may use.
func imageSlug(ref any) string {
	var id int64
	switch v := ref.(type) {
	case string:
		v = strings.TrimSpace(v)
		if images[v] != nil {
			return v
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return ""
		}
		id = n
	case float64:
		id = int64(v)
	default:
		return ""
	}
	for slug, image := range images {
		if image["id"] == int(id) {
			return slug
		}
	}
	return ""
}

func (a *api) deleteDroplet(w http.ResponseWriter, id string) {
	d := a.droplet(id)
	if d == nil {
		notFound(w)
		return
	}
	for i, existing := range a.droplets {
		if existing == d {
			a.droplets = append(a.droplets[:i], a.droplets[i+1:]...)
			break
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// dropletAction starts a power action; the droplet reaches its new status
// once the settle time has passed.
func (a *api) dropletAction(w http.ResponseWriter, id string, body map[string]any) {
	d := a.droplet(id)
	if d == nil {
		notFound(w)
		return
	}
	kind, _ := body["type"].(string)
	var target string
	switch kind {
	case "power_on":
		target = "active"
	case "power_off", "shutdown":
		target = "off"
	default:
		unprocessable(w, fmt.Sprintf("%s is not a valid action type", kind))
		return
	}
	if d.next != "" {
		unprocessable(w, "Droplet already has a pending event.")
		return
	}
	now := a.now()
	d.next, d.settleAt = target, now.Add(a.settle)
	a.nextID++
	reply(w, http.StatusCreated, map[string]any{"action": actionJSON(a.nextID, kind, d, now)})
}

// keyID resolves an ssh_keys entry, an id or a fingerprint, to a key of
// the account.
func (a *api) keyID(ref any) (int64, bool) {
	for _, k := range a.keys {
		switch v := ref.(type) {
		case float64:
			if float64(k["id"].(int64)) == v {
				return k["id"].(int64), true
			}
		case string:
			if k["fingerprint"] == v || strconv.FormatInt(k["id"].(int64), 10) == v {
				return k["id"].(int64), true
			}
		}
	}
	return 0, false
}

func (a *api) createKey(w http.ResponseWriter, body map[string]any) {
	name, _ := body["name"].(string)
	public, _ := body["public_key"].(string)
	if strings.TrimSpace(name) == "" {
		unprocessable(w, "Name can't be blank")
		return
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(public))
	if err != nil {
		unprocessable(w, "SSH Key is invalid or incorrectly formatted")
		return
	}
	fingerprint := ssh.FingerprintLegacyMD5(pub)
	for _, k := range a.keys {
		if k["fingerprint"] == fingerprint {
			unprocessable(w, "SSH Key is already in use on your account")
			return
		}
	}
	a.nextID++
	key := map[string]any{"id": a.nextID, "name": name, "fingerprint": fingerprint, "public_key": strings.TrimSpace(public)}
	a.keys = append(a.keys, key)
	reply(w, http.StatusCreated, map[string]any{"ssh_key": key})
}

func (f Fault) validate() error {
	if f.Status < 400 || f.Status > 599 || f.Count < 1 {
		return fmt.Errorf("a fault needs a status of 400-599 and a count of at least 1, got %d and %d", f.Status, f.Count)
	}
	return nil
}

// forced answers a request with the first matching fault, if any.
func (a *api) forced(w http.ResponseWriter, r *http.Request) bool {
	for i := range a.faults {
		if f := a.faults[i]; (f.Method != "" && f.Method != r.Method) || !strings.HasPrefix(r.URL.Path, f.Path) {
			continue
		}
		// Copied before the queue shifts under it.
		f := a.faults[i]
		if a.faults[i].Count--; a.faults[i].Count <= 0 {
			a.faults = append(a.faults[:i], a.faults[i+1:]...)
		}
		if f.RetryAfter != "" {
			w.Header().Set("Retry-After", f.RetryAfter)
		}
		switch {
		case f.Status == http.StatusTooManyRequests:
			w.Header().Set("Ratelimit-Remaining", "0")
			apiError(w, f.Status, "too_many_requests", "API Rate limit exceeded.")
		case f.Status >= 500:
			apiError(w, f.Status, "server_error", "Server was unable to give you a response.")
		default:
			apiError(w, f.Status, strings.ToLower(strings.ReplaceAll(http.StatusText(f.Status), " ", "_")), http.StatusText(f.Status))
		}
		return true
	}
	return false
}

// control is the fake's own endpoint, outside the API: POST /_fake/faults
// queues a fault, DELETE /_fake/faults clears them.
func (a *api) control(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/_fake/faults" {
		http.NotFound(w, r)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch r.Method {
	case http.MethodPost:
		var f Fault
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&f); err != nil || f.validate() != nil {
			http.Error(w, `want {"status":400-599,"count":>=1,"method"?,"path"?,"retry_after"?}`, http.StatusBadRequest)
			return
		}
		a.faults = append(a.faults, f)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		a.faults = nil
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
