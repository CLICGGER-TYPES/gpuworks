package slurmcluster

import (
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// setupSeen says whether the memory saw the fake's entry set up.
func setupSeen(m *Memory) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.seen[fakeEntryID]
	return e != nil && !e.setupAt.IsZero()
}

func TestSetupOfAnEntry(t *testing.T) {
	f := newEntryFake()
	got, err := SetupOf(f, fakeEntryUUID)
	if err != nil {
		t.Fatal(err)
	}
	const script = "https://gw.example:8800/slurm/setup.sh?token=" + fakeEntryToken
	want := Setup{
		Commands: Commands{
			Setup:           "curl -fsSL '" + script + "' | sudo sh",
			Check:           "curl -fsSL '" + script + "&check=1' | sudo sh -s -- --check",
			Remove:          "curl -fsSL '" + script + "' | sudo sh -s -- --remove",
			UninstallAgents: "curl -fsSL '" + script + "' | sudo sh -s -- --uninstall-agents",
		},
		ScriptURL:      script,
		CheckScriptURL: "https://gw.example:8800/slurm/check.sh?token=" + fakeEntryToken,
	}
	if got != want {
		t.Fatalf("setup = %+v\nwant %+v", got, want)
	}
	// A revoked entry takes no new nodes, and can still be taken out.
	revoked := time.Now()
	f.entry.RevokedAt = &revoked
	got, err = SetupOf(f, fakeEntryUUID)
	if want := (Setup{Commands: Commands{Remove: want.Remove, UninstallAgents: want.UninstallAgents}}); err != nil || got != want {
		t.Fatalf("setup of a revoked entry = %+v, %v\nwant %+v", got, err, want)
	}
	_, err = SetupOf(f, "missing")
	wantFailure(t, err, KindNotFound, slurmmodel.ErrNotFound)
	f.fail["by uuid"] = errDisk
	_, err = SetupOf(f, fakeEntryUUID)
	wantFailure(t, err, KindInternal, errDisk)
}

// The fetch counts as the setup having run unless it only checks, also of an
// entry whose stored settings no script can carry; an entry that was not
// found has nothing seen of it.
func TestSetupScriptByToken(t *testing.T) {
	revoked := time.Now()
	for _, tc := range []struct {
		name      string
		edit      func(*entryFake)
		token     string
		checkOnly bool
		check     func(*testing.T, error)
		seen      bool
	}{
		{"served", nil, fakeEntryToken, false, nil, true},
		{"to check only", nil, fakeEntryToken, true, nil, false},
		{"revoked", func(f *entryFake) { f.entry.RevokedAt = &revoked }, fakeEntryToken, false, nil, true},
		{"stored settings refused", func(f *entryFake) { f.entry.ServerURL = "gw" }, fakeEntryToken, false, wantBadStoredURL, true},
		{"unknown token", nil, "nope", false, func(t *testing.T, err error) { wantFailure(t, err, KindNotFound, slurmmodel.ErrTokenUnknown) }, false},
		{"unreadable", func(f *entryFake) { f.fail["by token"] = errDisk }, fakeEntryToken, false,
			func(t *testing.T, err error) { wantFailure(t, err, KindInternal, errDisk) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, m := newEntryFake(), New()
			if tc.edit != nil {
				tc.edit(f)
			}
			script, err := m.SetupScriptByToken(f, tc.token, tc.checkOnly)
			if tc.check != nil {
				tc.check(t, err)
				if script != "" {
					t.Fatal("a refused fetch answered a script")
				}
			} else if err != nil || !strings.HasPrefix(script, "#!/bin/sh") || !strings.Contains(script, fakeEntryToken) {
				t.Fatalf("script = %.40q, %v; want the setup script with the token", script, err)
			}
			f.wantCalls(t, "by token")
			if got := setupSeen(m); got != tc.seen {
				t.Fatalf("setup seen = %v, want %v", got, tc.seen)
			}
		})
	}
}

// A code is spent whatever comes of it, and its fetch is not the setup
// having run.
func TestSetupScriptByCode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*entryFake)
		entry uint
		check func(*testing.T, error)
	}{
		{"served", nil, fakeEntryID, nil},
		{"the entry is gone", nil, 99, func(t *testing.T, err error) { wantFailure(t, err, KindNotFound, slurmmodel.ErrNotFound) }},
		{"unreadable", func(f *entryFake) { f.fail["by id"] = errDisk }, fakeEntryID, func(t *testing.T, err error) { wantFailure(t, err, KindInternal, errDisk) }},
		{"stored settings refused", func(f *entryFake) { f.entry.ServerURL = "gw" }, fakeEntryID, wantBadStoredURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, m := newEntryFake(), New()
			if tc.edit != nil {
				tc.edit(f)
			}
			code, err := m.IssueSetupCode(tc.entry)
			if err != nil {
				t.Fatal(err)
			}
			script, err := m.SetupScriptByCode(f, code)
			if tc.check != nil {
				tc.check(t, err)
			} else if err != nil || !strings.Contains(script, fakeEntryToken) {
				t.Fatalf("script = %.40q, %v; want the setup script with the token", script, err)
			}
			_, err = m.SetupScriptByCode(f, code)
			wantFailure(t, err, KindNotFound, slurmmodel.ErrTokenUnknown)
			// A code that is not live reads no entry.
			f.wantCalls(t, "by id")
			if setupSeen(m) {
				t.Fatal("a fetch by code counted as the setup having run")
			}
		})
	}
}

func TestCheckScriptByToken(t *testing.T) {
	f := newEntryFake()
	script, err := CheckScriptByToken(f, fakeEntryToken)
	if err != nil || !strings.HasPrefix(script, "#!/bin/sh") || strings.Contains(script, fakeEntryToken) {
		t.Fatalf("script = %.40q, %v; want the check script without the token", script, err)
	}
	_, err = CheckScriptByToken(f, "nope")
	wantFailure(t, err, KindNotFound, slurmmodel.ErrTokenUnknown)
	f.entry.ServerURL = "gw"
	_, err = CheckScriptByToken(f, fakeEntryToken)
	wantBadStoredURL(t, err)
	f.fail["by token"] = errDisk
	_, err = CheckScriptByToken(f, fakeEntryToken)
	wantFailure(t, err, KindInternal, errDisk)
}

func TestReadableSetupScriptIsTheServedOneWithoutTheToken(t *testing.T) {
	f := newEntryFake()
	readable, err := ReadableSetupScript(f, fakeEntryUUID)
	if err != nil || strings.Contains(readable, fakeEntryToken) || !strings.Contains(readable, RedactedToken) {
		t.Fatalf("script = %.40q, %v; want it with the placeholder and without the token", readable, err)
	}
	served, err := New().SetupScriptByToken(f, fakeEntryToken, true)
	if err != nil || strings.ReplaceAll(served, fakeEntryToken, RedactedToken) != readable {
		t.Fatalf("the script to read is not the one served, token aside (%v)", err)
	}
	_, err = ReadableSetupScript(f, "missing")
	wantFailure(t, err, KindNotFound, slurmmodel.ErrNotFound)
	f.entry.ServerURL = "gw"
	_, err = ReadableSetupScript(f, fakeEntryUUID)
	wantBadStoredURL(t, err)
	f.fail["by uuid"] = errDisk
	_, err = ReadableSetupScript(f, fakeEntryUUID)
	wantFailure(t, err, KindInternal, errDisk)
}
