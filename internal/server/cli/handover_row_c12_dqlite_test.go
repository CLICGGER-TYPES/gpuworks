//go:build linux && dqlite && hamatrix

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/testenv/fakedigitalocean"
)

// cloudAccount is the DigitalOcean account C12 rents from: the fake API in
// the test process (internal/testenv/fakedigitalocean, the same package the
// standalone fake for real hosts serves), added once as a provider account.
// The members reach it through slowCreates, which holds each droplet create's
// answer for createHeld after the fake has created the droplet, so a rent
// sent just before an event is still waiting for its answer when the
// leadership changes: the droplet exists at DigitalOcean while the request
// that made it may not finish.
type cloudAccount struct {
	once     sync.Once
	fake     *fakedigitalocean.Server
	provider uint
	rented   int
	// outcomes is each event's rent outcome, logged at the end.
	mu       sync.Mutex
	outcomes map[string]string
}

const (
	// cloudSettle is how long a new droplet takes to become active.
	cloudSettle = 20 * time.Second
	// createHeld is how long a droplet create's answer is held back: past
	// the event's start, well inside the provider client's 60 s timeout.
	createHeld = 15 * time.Second
)

func (c *handoverCluster) cloud(t *testing.T) *cloudAccount {
	t.Helper()
	a := &c.cloudAccount
	a.once.Do(func() {
		fake, err := fakedigitalocean.Start(fakedigitalocean.Options{Token: "handover-do-token", Settle: cloudSettle})
		if err != nil {
			t.Fatalf("start the fake DigitalOcean API: %v", err)
		}
		c.root.Cleanup(func() { _ = fake.Close() })
		slow := slowCreates(c.root, fake.URL)
		account := fake.Account("handover-do")
		account["endpoint"] = slow
		var created struct {
			ID uint `json:"id"`
		}
		c.api(t, http.MethodPost, "/api/v1/providers", account, http.StatusCreated, &created)
		a.fake, a.provider, a.outcomes = fake, created.ID, map[string]string{}
		c.root.Cleanup(func() { a.report(c.root) })
	})
	if a.fake == nil {
		t.Fatal("the fake DigitalOcean account was not set up")
	}
	return a
}

// slowCreates forwards to the fake API and, for POST /v2/droplets, holds the
// fake's answer for createHeld before passing it on.
func slowCreates(t *testing.T, upstream string) string {
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(r *http.Response) error {
		if r.Request.Method == http.MethodPost && r.Request.URL.Path == "/v2/droplets" {
			time.Sleep(createHeld)
		}
		return nil
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	return server.URL
}

func (a *cloudAccount) record(event, outcome string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.outcomes[event] = outcome
}

// report logs which events' rents answered and which failed, so a run shows
// whether the failed-rent branch was exercised.
func (a *cloudAccount) report(t *testing.T) {
	a.mu.Lock()
	defer a.mu.Unlock()
	events := make([]string, 0, len(a.outcomes))
	for ev := range a.outcomes {
		events = append(events, ev)
	}
	sort.Strings(events)
	for _, ev := range events {
		t.Logf("C12 rent under %s: %s", ev, a.outcomes[ev])
	}
}

// cloudInstance is a provider instance as GET /api/v1/providers/{id}/instances
// lists it.
type cloudInstance struct {
	ExternalID string `json:"external_id"`
	Name       string `json:"name"`
	Power      string `json:"power"`
	PublicIP   string `json:"public_ip"`
}

// rentResult is how the rent request ended.
type rentResult struct {
	rented cloudInstance
	err    error
}

// rentAcrossTheEvent is C12's clause that a rent in progress during a
// leader change leaves no duplicate and no orphan instance. The rent goes to
// the leader just before the event, and its answer is held until after the
// droplet exists at DigitalOcean, so the event can cut the request off.
// Renting is one synchronous request, and the platform's list of a
// provider's instances is filled by a sync an operator asks for: no
// leader-only worker owns either, so the check is that the replicated store
// ends right whichever way the request ended.
//
//   - The rent answered: a sync through any member lists the droplet once,
//     by its external id, running with its address; the account created it
//     once; releasing it through the new leader removes the droplet and the
//     row.
//   - The rent failed or its connection dropped: after a sync the account
//     either created no droplet of that name, or the sync lists it exactly
//     once and releasing it removes it at DigitalOcean. A droplet alive at
//     DigitalOcean that the platform does not list is an orphan the user
//     pays for, and fails the cell.
//
// The cell's other clause, a trusted host key kept by instance id in the
// replicated database and checked by any leader, is not implemented yet
// (GWKS-832) and is not driven here.
func (c *handoverCluster) rentAcrossTheEvent(t *testing.T) func(t *testing.T) error {
	a := c.cloud(t)
	a.rented++
	event := strings.SplitN(t.Name(), "/", 3)[1]
	name := fmt.Sprintf("handover-c12-%d", a.rented)
	path := fmt.Sprintf("/api/v1/providers/%d", a.provider)
	body := map[string]any{"name": name, "region": "tor1", "extra": map[string]string{"size": "gpu-4000adax1-20gb"}}
	// One request to the leader, the member most events end: trying
	// another member after an answer would rent a second droplet.
	leader := c.leadership(t, nil, time.Minute)
	done := make(chan rentResult, 1)
	go func() {
		var r rentResult
		r.err = c.tryOn(leader, http.MethodPost, path+"/instances", body, http.StatusCreated, &r.rented)
		done <- r
	}()
	c.arm("C12", func() (string, error) {
		if len(done) > 0 {
			return "", fmt.Errorf("the rent of %s had already ended", name)
		}
		return fmt.Sprintf("the rent of %s sent to %s has not been answered", name, leader.name), nil
	})
	return func(t *testing.T) error {
		var result rentResult
		select {
		case result = <-done:
		case <-time.After(2 * time.Minute):
			return fmt.Errorf("the rent of %s sent to %s did not end within 2 minutes", name, leader.name)
		}
		if result.err == nil {
			if result.rented.ExternalID == "" {
				return fmt.Errorf("the rent of %s answered 201 without an external id: %+v", name, result.rented)
			}
			a.record(event, "answered "+result.rented.ExternalID)
			return c.rentLanded(t, a, path, name, result.rented.ExternalID)
		}
		// The record keeps the answer as it came: status, how long it took,
		// the refusal reason and Retry-After, and the error text.
		a.record(event, "failed: "+result.err.Error())
		t.Logf("the rent of %s sent to %s failed: %v", name, leader.name, result.err)
		var status *handoverStatusError
		if !errors.As(result.err, &status) {
			// No answer: the event cut the rent (the member stopped or
			// lost its connection).
			return c.rentFailed(t, a, path, name)
		}
		// An answer is never taken as the event cutting the rent unless
		// it is a refusal the card allows (a 503 naming why and when to
		// ask again) or the ADR 0147 post-mutation cut answer (500
		// CLUSTER_WRITE_OUTCOME_UNKNOWN without Retry-After/refusal headers,
		// because POST /v2/droplets may already have created a billed
		// droplet). Any other answer (such as 424 FAILED_DEPENDENCY with
		// raw "context canceled", or a 503 without a refusal reason) fails
		// the cell as recorded; the rent is still checked for an orphan.
		leaked := c.rentFailed(t, a, path, name)
		switch {
		case status.code == http.StatusServiceUnavailable && status.refused:
			return leaked
		case isOutcomeUnknownAnswer(status):
			return leaked
		case leaked != nil:
			return errors.Join(fmt.Errorf("the rent of %s was answered, not refused with a reason: %w", name, result.err), leaked)
		case status.code == http.StatusServiceUnavailable && status.took < noDataWithin:
			// A 503 without a refusal reason answered within 5 s: this
			// round has no data on the cell (noDataWithin), its record
			// kept.
			return noData{fmt.Errorf("the rent of %s: %w", name, result.err)}
		}
		return fmt.Errorf("the rent of %s was answered, not refused with a reason: %w", name, result.err)
	}
}

// isOutcomeUnknownAnswer reports the ADR 0147 decision 2 / GWKS-1153 answer
// for a mutating request cut by a generation drain after an outbound call or
// commit may have taken effect: HTTP 500 with code CLUSTER_WRITE_OUTCOME_UNKNOWN
// and neither Retry-After nor X-Gpuworks-Refusal.
func isOutcomeUnknownAnswer(status *handoverStatusError) bool {
	if status == nil || status.code != http.StatusInternalServerError || status.refused || status.refusal != "" || status.retryAfter != "" {
		return false
	}
	var body struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(status.body, &body) == nil && body.Code == messages.ErrorClusterWriteOutcomeUnknown
}

// cloudRows syncs the account through any member and returns the instances
// listed under name.
func (c *handoverCluster) cloudRows(path, name string) ([]cloudInstance, error) {
	if err := c.try(http.MethodPost, path+"/sync", nil, http.StatusOK, nil); err != nil {
		return nil, err
	}
	var page struct {
		Items []cloudInstance `json:"items"`
	}
	if err := c.try(http.MethodGet, path+"/instances", nil, http.StatusOK, &page); err != nil {
		return nil, err
	}
	var rows []cloudInstance
	for _, row := range page.Items {
		if row.Name == name {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// rentLanded checks an answered rent: listed once, running, created once,
// then released.
func (c *handoverCluster) rentLanded(t *testing.T, a *cloudAccount, path, name, external string) error {
	var last string
	for deadline := time.Now().Add(time.Minute + cloudSettle); ; time.Sleep(time.Second) {
		rows, err := c.cloudRows(path, name)
		if err == nil && len(rows) == 1 && rows[0].ExternalID == external && rows[0].Power == "running" && rows[0].PublicIP != "" {
			break
		}
		last = fmt.Sprintf("%v; rows %+v", err, rows)
		if time.Now().After(deadline) {
			return fmt.Errorf("the droplet rented across the event (%s) is not listed once, running: %s", external, last)
		}
	}
	if n := a.fake.Created(name); n != 1 {
		return fmt.Errorf("the account created %d droplets named %s for one rent", n, name)
	}
	return c.release(a, path, name, external)
}

// rentFailed checks a rent whose request did not answer: no droplet, or
// one the sync adopts and the platform can release.
func (c *handoverCluster) rentFailed(t *testing.T, a *cloudAccount, path, name string) error {
	var rows []cloudInstance
	var err error
	for deadline := time.Now().Add(time.Minute + cloudSettle); ; time.Sleep(time.Second) {
		rows, err = c.cloudRows(path, name)
		created := a.fake.Created(name)
		alive := 0
		for _, d := range a.fake.Droplets() {
			if d.Name == name {
				alive++
			}
		}
		switch {
		case err != nil:
		case created == 0 && len(rows) == 0:
			return nil
		case created > 1:
			return fmt.Errorf("the account created %d droplets named %s for one rent", created, name)
		case len(rows) == 1 && rows[0].Power == "running" && alive == 1:
			return c.release(a, path, name, rows[0].ExternalID)
		}
		if time.Now().After(deadline) {
			if alive > 0 && len(rows) == 0 {
				return fmt.Errorf("orphan: %d droplet(s) named %s are alive at DigitalOcean and the platform lists none after a sync (created %d)", alive, name, created)
			}
			return fmt.Errorf("after the failed rent of %s: created %d, alive %d, listed %+v (%v)", name, created, alive, rows, err)
		}
	}
}

// release releases external through the platform and requires both the
// droplet and the row gone.
func (c *handoverCluster) release(a *cloudAccount, path, name, external string) error {
	if err := c.retryUnavailable(http.MethodDelete, path+"/instances/"+external, nil, http.StatusOK, nil, time.Minute); err != nil {
		return fmt.Errorf("release %s: %w", external, err)
	}
	for _, d := range a.fake.Droplets() {
		if d.Name == name {
			return fmt.Errorf("droplet %s is still at DigitalOcean after its release (%s)", name, d.Status)
		}
	}
	var page struct {
		Items []cloudInstance `json:"items"`
	}
	if err := c.try(http.MethodGet, path+"/instances", nil, http.StatusOK, &page); err != nil {
		return err
	}
	for _, row := range page.Items {
		if row.ExternalID == external || row.Name == name {
			return fmt.Errorf("the released droplet %s is still listed: %+v", external, row)
		}
	}
	return nil
}
