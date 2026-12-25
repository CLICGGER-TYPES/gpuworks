package auditaccess

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auth"
)

// The cursor of a tenant shows nothing of the storage's own, which counts the
// events of all tenants: not in its text, not in its length, and not by being
// equal to another.
func TestATenantsCursorTellsNothing(t *testing.T) {
	onEachStorage(t, func(t *testing.T, k kept) {
		r := readerOf(t, k.st, testMaster)
		storage, err := k.st.AuditReader()
		if err != nil {
			t.Fatal(err)
		}
		k.add(change(1, "a", 1), change(1, "b", 2))
		seen := map[string]bool{}
		length := 0
		for round := range 3 {
			own, err := storage.Query(t.Context(), auditlog.Query{Scope: auditlog.Tenant(1), Limit: 1})
			if err != nil || own.Next == "" {
				t.Fatalf("the storage's cursor is %q, %v", own.Next, err)
			}
			for range 2 {
				_, cursor, err := r.Tenant(t.Context(), 1, TenantFilter{}, "", 1)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := base64.RawURLEncoding.DecodeString(cursor)
				if err != nil || !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(cursor) {
					t.Fatalf("the cursor %q is not in the alphabet of a URL: %v", cursor, err)
				}
				inner, err := base64.RawURLEncoding.DecodeString(string(own.Next))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(cursor, string(own.Next)) || bytes.Contains(raw, []byte(own.Next)) || bytes.Contains(raw, inner) {
					t.Errorf("round %d: the cursor shows the storage's own", round)
				}
				if length == 0 {
					length = len(cursor)
				}
				if len(cursor) != length {
					t.Errorf("round %d: the cursor has %d characters, before it had %d", round, len(cursor), length)
				}
				if seen[cursor] {
					t.Errorf("round %d: two answers have the same cursor", round)
				}
				seen[cursor] = true
			}
			// Another tenant does much, and tenant 1 one thing more.
			var others []auditlog.Event
			for i := range auditlog.MaxBatch {
				others = append(others, change(2, fmt.Sprint(i), 3))
			}
			k.add(others...)
			k.add(change(1, "later", int64(10+round)))
		}
	})
}

// A cursor holds for the read it was made for: the same tenant, filter, kind
// of read and key.
func TestACursorHoldsForItsOwnReadOnly(t *testing.T) {
	onEachStorage(t, func(t *testing.T, k kept) {
		k.add(some()...)
		r := readerOf(t, k.st, testMaster)
		filter := TenantFilter{From: at(0), To: at(9), ObjectKind: "deployment"}
		_, cursor, err := r.Tenant(t.Context(), 1, filter, "", 1)
		if err != nil || cursor == "" {
			t.Fatalf("the cursor is %q, %v", cursor, err)
		}
		// The size of the page may change, and the same time in another form.
		same := filter
		same.From = same.From.UTC()
		if events, next, err := r.Tenant(t.Context(), 1, same, cursor, 5); err != nil || objects(events) != "c a" || next != "" {
			t.Fatalf("the next page = %q, next %q, %v", objects(events), next, err)
		}
		if events, _, err := readerOf(t, k.st, testMaster).Tenant(t.Context(), 1, filter, cursor, 1); err != nil || objects(events) != "c" {
			t.Errorf("another server with the same secret read %q, %v", objects(events), err)
		}

		_, _, err = r.Tenant(t.Context(), 2, filter, cursor, 1)
		wantCursorRefused(t, "another tenant", err)
		_, _, err = readerOf(t, k.st, "another secret").Tenant(t.Context(), 1, filter, cursor, 1)
		wantCursorRefused(t, "another key", err)
		_, _, err = r.Platform(t.Context(), PlatformFilter{TenantFilter: filter, TenantID: 1}, cursor, 1)
		wantCursorRefused(t, "the platform's read of the same tenant", err)
		for name, edit := range map[string]func(*TenantFilter){
			"from": func(f *TenantFilter) { f.From = at(1) }, "to": func(f *TenantFilter) { f.To = at(8) },
			"no to": func(f *TenantFilter) { f.To = time.Time{} },
			"actor": func(f *TenantFilter) { f.ActorUserID = 1 }, "action": func(f *TenantFilter) { f.Action = "deployments.update" },
			"result": func(f *TenantFilter) { f.Result = auditlog.ResultOK }, "kind": func(f *TenantFilter) { f.ObjectKind = "" },
			"object": func(f *TenantFilter) { f.ObjectID = "a" },
		} {
			other := filter
			edit(&other)
			_, _, err := r.Tenant(t.Context(), 1, other, cursor, 1)
			wantCursorRefused(t, "another filter: "+name, err)
		}

		platform := PlatformFilter{ClientAddr: "192.0.2.7"}
		_, cursor, err = r.Platform(t.Context(), platform, "", 1)
		if err != nil || cursor == "" {
			t.Fatalf("the platform's cursor is %q, %v", cursor, err)
		}
		if events, _, err := r.Platform(t.Context(), platform, cursor, 1); err != nil || platformObjects(events) != "c1" {
			t.Errorf("the platform's next page = %q, %v", platformObjects(events), err)
		}
		for name, other := range map[string]PlatformFilter{
			"no address": {}, "a credential": {ClientAddr: "192.0.2.7", CredentialRef: "s:77"}, "one tenant": {ClientAddr: "192.0.2.7", TenantID: 1},
		} {
			_, _, err := r.Platform(t.Context(), other, cursor, 1)
			wantCursorRefused(t, "another platform filter: "+name, err)
		}
		_, _, err = r.Tenant(t.Context(), 1, TenantFilter{}, cursor, 1)
		wantCursorRefused(t, "the platform's cursor in a tenant's read", err)
	})
}

// Whatever is not a cursor is refused, and never read as the first page.
func TestADamagedCursorIsRefused(t *testing.T) {
	onEachStorage(t, func(t *testing.T, k kept) {
		k.add(some()...)
		r := readerOf(t, k.st, testMaster)
		_, good, err := r.Tenant(t.Context(), 1, TenantFilter{}, "", 1)
		if err != nil {
			t.Fatal(err)
		}
		storage, err := k.st.AuditReader()
		if err != nil {
			t.Fatal(err)
		}
		own, err := storage.Query(t.Context(), auditlog.Query{Scope: auditlog.Tenant(1), Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		flipped := []byte(good)
		if flipped[40]++; flipped[40] == 'Z'+1 || flipped[40] == 'z'+1 || flipped[40] == '9'+1 || flipped[40] == '-'+1 || flipped[40] == '_'+1 {
			flipped[40] = 'A'
		}
		for name, bad := range map[string]string{
			"cut": good[:len(good)-4], "longer": good + "AAAA", "changed": string(flipped), "one character": "A",
			"spaces": " ", "no base64": "!!", "the storage's own": string(own.Next),
		} {
			events, next, err := r.Tenant(t.Context(), 1, TenantFilter{}, bad, 1)
			wantCursorRefused(t, name, err)
			if len(events) != 0 || next != "" {
				t.Errorf("%s: read %d events, next %q", name, len(events), next)
			}
		}
	})
}

func wantCursorRefused(t *testing.T, what string, err error) {
	t.Helper()
	wantField(t, what, err, "cursor")
	if !errors.Is(err, auditlog.ErrCursorInvalid) {
		t.Errorf("%s: %v does not wrap ErrCursorInvalid", what, err)
	}
}

// Neither a cursor nor a cloud credential can be read as the other, though
// both are encrypted under one master secret.
func TestACursorIsNoCredential(t *testing.T) {
	r := readerOn(t, answers{page: auditlog.Page{Next: "next"}})
	_, cursor, err := r.Tenant(t.Context(), 1, TenantFilter{}, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := auth.NewSecretbox(testMaster)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		t.Fatal(err)
	}
	if text, err := credentials.Decrypt(base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Errorf("the credentials' key reads the cursor: %s", text)
	}
	bound, err := boundTo("tenant:1", auditlog.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.openCursor(cursor, bound); err != nil {
		t.Fatalf("the reader does not read its own cursor: %v", err)
	}
	// The same text under the credentials' key.
	forged := &Reader{cursors: credentials}
	sealed, err := forged.sealCursor("next", bound)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.openCursor(sealed, bound)
	wantCursorRefused(t, "a ciphertext of the credentials' key", err)
	// A cursor of another version.
	old := bound
	old.Version++
	if sealed, err = r.sealCursor("next", old); err != nil {
		t.Fatal(err)
	}
	_, err = r.openCursor(sealed, bound)
	wantCursorRefused(t, "another version", err)
}

// A cursor the storage itself no longer takes is refused as the reader's own.
func TestACursorTheStorageRefuses(t *testing.T) {
	r := readerOn(t, answers{err: fmt.Errorf("after a change of storage: %w", auditlog.ErrCursorInvalid)})
	bound, err := boundTo("tenant:1", auditlog.Query{Scope: auditlog.Tenant(1)})
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := r.sealCursor("of the storage before", bound)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = r.Tenant(t.Context(), 1, TenantFilter{}, cursor, 1)
	wantCursorRefused(t, "a cursor of another storage", err)
}

// Without a secret there is no reader: its cursors would be in the open.
func TestAReaderNeedsASecret(t *testing.T) {
	if _, err := NewReader(nil, ""); err == nil {
		t.Error("a reader was made without a master secret")
	}
}
