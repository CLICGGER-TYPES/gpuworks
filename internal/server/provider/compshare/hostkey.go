package compshare

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/provision"
)

const (
	providerKindCompShare  = "compshare"
	legacyHostKeysFileName = "compshare-hostkeys.json"
)

// memoryInstanceHostKeys is an in-memory provider.InstanceHostKeyStore used by
// standalone drivers in tests before a replicated store is attached.
type memoryInstanceHostKeys struct {
	mu          sync.Mutex
	pins        map[string]string
	endpointIDs map[string][]string
}

func newMemoryInstanceHostKeys() *memoryInstanceHostKeys {
	return &memoryInstanceHostKeys{
		pins:        map[string]string{},
		endpointIDs: map[string][]string{},
	}
}

func (s *memoryInstanceHostKeys) LookupHostKey(providerKind, externalID string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.pins[providerKind+"\x00"+externalID]
	return v, ok, nil
}

func (s *memoryInstanceHostKeys) TrustHostKey(providerKind, externalID, fingerprint, _ string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := providerKind + "\x00" + externalID
	if existing, ok := s.pins[k]; ok {
		return existing, false, nil
	}
	s.pins[k] = fingerprint
	return fingerprint, true, nil
}

func (s *memoryInstanceHostKeys) InstanceExternalIDsForEndpoint(_, endpoint string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := s.endpointIDs[endpoint]
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]string, len(ids))
	copy(out, ids)
	return out, nil
}

// legacyHostKeysFile holds a read-only snapshot of the pre-GWKS-832 local
// compshare-hostkeys.json file for one-time migration and read-time promotion
// into the replicated provider_ssh_host_keys table.
//
// compat: until v26.12
type legacyHostKeysFile struct {
	mu      sync.Mutex
	path    string
	exists  bool
	loadErr error
	pins    map[string]string
}

// loadLegacyCompShareHostKeys reads and strictly validates a legacy
// compshare-hostkeys.json file without ever writing to it.
//
// compat: until v26.12
func loadLegacyCompShareHostKeys(path string) (*legacyHostKeysFile, error) {
	f := &legacyHostKeysFile{path: path, pins: map[string]string{}}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return f, nil
		}
		f.loadErr = fmt.Errorf("read legacy compshare host keys: %w", err)
		return f, f.loadErr
	}
	f.exists = true
	pins, err := parseLegacyHostKeysJSON(raw)
	if err != nil {
		f.loadErr = fmt.Errorf("decode legacy compshare host keys: %w", err)
		return f, f.loadErr
	}
	f.pins = pins
	return f, nil
}

func parseLegacyHostKeysJSON(raw []byte) (map[string]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("expected JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("expected JSON object")
	}
	out := map[string]string{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		endpoint, ok := keyTok.(string)
		if !ok || strings.TrimSpace(endpoint) == "" {
			return nil, errors.New("host-key endpoint must be a non-empty string")
		}
		if _, dup := out[endpoint]; dup {
			return nil, fmt.Errorf("duplicate host-key endpoint %q", endpoint)
		}
		valTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		fp, ok := valTok.(string)
		if !ok || strings.TrimSpace(fp) == "" {
			return nil, fmt.Errorf("host-key fingerprint for %q must be a non-empty string", endpoint)
		}
		out[endpoint] = strings.TrimSpace(fp)
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, errors.New("expected end of JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON data")
	}
	return out, nil
}

func (f *legacyHostKeysFile) validate() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loadErr
}

func (f *legacyHostKeysFile) lookup(endpoint string) (string, bool, error) {
	if f == nil {
		return "", false, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loadErr != nil {
		return "", false, f.loadErr
	}
	fp, ok := f.pins[endpoint]
	return fp, ok, nil
}

func (f *legacyHostKeysFile) markPromoted(endpoint string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pins, endpoint)
}

func (f *legacyHostKeysFile) importInto(store provider.InstanceHostKeyStore) (imported int, pending int, err error) {
	if f == nil || store == nil {
		return 0, 0, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loadErr != nil {
		return 0, 0, f.loadErr
	}
	if !f.exists {
		return 0, 0, nil
	}
	endpoints := make([]string, 0, len(f.pins))
	for ep := range f.pins {
		endpoints = append(endpoints, ep)
	}
	sort.Strings(endpoints)
	for _, ep := range endpoints {
		ids, err := store.InstanceExternalIDsForEndpoint(providerKindCompShare, ep)
		if err != nil {
			return imported, pending, err
		}
		if len(ids) != 1 {
			pending++
			continue
		}
		_, created, err := store.TrustHostKey(providerKindCompShare, ids[0], f.pins[ep], ep)
		if err != nil {
			return imported, pending, err
		}
		if created {
			imported++
		}
		delete(f.pins, ep)
	}
	if pending == 0 && f.exists && f.path != "" {
		if err := os.Rename(f.path, f.path+".imported"); err != nil && !os.IsNotExist(err) {
			return imported, pending, fmt.Errorf("rename imported legacy compshare host keys: %w", err)
		}
		f.exists = false
	}
	return imported, pending, nil
}

// instanceHostKeyVerifier implements provision.HostKeyStore and
// provision.HostKeyVerifier for one CompShare instance.
type instanceHostKeyVerifier struct {
	externalID string
	store      provider.InstanceHostKeyStore
	legacy     *legacyHostKeysFile
}

var (
	_ provision.HostKeyStore    = (*instanceHostKeyVerifier)(nil)
	_ provision.HostKeyVerifier = (*instanceHostKeyVerifier)(nil)
)

func (v *instanceHostKeyVerifier) keyID(endpoint string) string {
	if id := strings.TrimSpace(v.externalID); id != "" {
		return id
	}
	return strings.TrimSpace(endpoint)
}

func (v *instanceHostKeyVerifier) Get(endpoint string) (string, bool) {
	if v == nil || v.store == nil {
		return "", false
	}
	fp, ok, err := v.store.LookupHostKey(providerKindCompShare, v.keyID(endpoint))
	if err == nil && ok {
		return fp, true
	}
	if err == nil && v.legacy != nil {
		if legacyFP, found, lerr := v.legacy.lookup(endpoint); lerr == nil && found {
			return legacyFP, true
		}
	}
	return "", false
}

func (v *instanceHostKeyVerifier) Put(endpoint, fingerprint string) error {
	if v == nil || v.store == nil {
		return errors.New("compshare: host key store is not configured")
	}
	committed, _, err := v.store.TrustHostKey(providerKindCompShare, v.keyID(endpoint), fingerprint, endpoint)
	if err != nil {
		return err
	}
	if committed != fingerprint {
		return provision.HostKeyMismatchError(endpoint)
	}
	return nil
}

// VerifyHostKey checks the presented SSH host key fingerprint against the
// replicated database pin for this CompShare instance. If no pin exists yet,
// it checks legacy compshare-hostkeys.json (promoting and verifying the legacy
// pin) and otherwise records the presented key via atomic TOFU.
func (v *instanceHostKeyVerifier) VerifyHostKey(endpoint, got string) error {
	if v == nil || v.store == nil {
		return errors.New("compshare: host key store is not configured")
	}
	id := v.keyID(endpoint)
	want, found, err := v.store.LookupHostKey(providerKindCompShare, id)
	if err != nil {
		return fmt.Errorf("compshare: lookup trusted ssh host key for %s: %w", id, err)
	}
	if found {
		if want != got {
			return provision.HostKeyMismatchError(endpoint)
		}
		return nil
	}
	if v.legacy != nil {
		legacyFP, ok, lerr := v.legacy.lookup(endpoint)
		if lerr != nil {
			return lerr
		}
		if ok {
			committed, _, err := v.store.TrustHostKey(providerKindCompShare, id, legacyFP, endpoint)
			if err != nil {
				return fmt.Errorf("compshare: persist migrated ssh host key for %s: %w", id, err)
			}
			v.legacy.markPromoted(endpoint)
			if committed != got {
				return provision.HostKeyMismatchError(endpoint)
			}
			return nil
		}
	}
	committed, _, err := v.store.TrustHostKey(providerKindCompShare, id, got, endpoint)
	if err != nil {
		return fmt.Errorf("compshare: persist trusted ssh host key for %s: %w", id, err)
	}
	if committed != got {
		return provision.HostKeyMismatchError(endpoint)
	}
	return nil
}

func hostKeyFingerprint(key ssh.PublicKey) string {
	sum := sha256.Sum256(key.Marshal())
	return "SHA256:" + strings.TrimRight(base64.RawStdEncoding.EncodeToString(sum[:]), "=")
}

func legacyHostKeysPath(dataDir string) string {
	return filepath.Join(dataDir, legacyHostKeysFileName)
}

// UseDataDir validates and loads any legacy compshare-hostkeys.json file from
// dir as read-only compatibility data. New trusted SSH host keys are persisted
// in the replicated database (provider_ssh_host_keys), never written back to
// the local file.
func (d *Driver) UseDataDir(dir string) error {
	legacy, err := loadLegacyCompShareHostKeys(legacyHostKeysPath(dir))
	if err != nil {
		return err
	}
	d.legacyKeys = legacy
	return nil
}

// WithHostKeyStore returns a driver copy backed by the replicated host-key
// store and optional legacy data directory, without mutating or inheriting
// legacy state from the registered prototype.
func (d *Driver) WithHostKeyStore(hostKeys provider.InstanceHostKeyStore, legacyDataDir string) provider.Driver {
	cp := *d
	if hostKeys != nil {
		cp.hostKeys = hostKeys
	}
	if strings.TrimSpace(legacyDataDir) != "" {
		legacy, _ := loadLegacyCompShareHostKeys(legacyHostKeysPath(legacyDataDir))
		cp.legacyKeys = legacy
	} else {
		cp.legacyKeys = nil
	}
	return &cp
}

// RebindHostKeyStore returns a driver copy bound to hostKeys while sharing the
// receiver's synchronized legacy host-key handle across a Service and its
// WithStore views (such as provSvc and termProvSvc in HA mode).
func (d *Driver) RebindHostKeyStore(hostKeys provider.InstanceHostKeyStore) provider.Driver {
	cp := *d
	if hostKeys != nil {
		cp.hostKeys = hostKeys
	}
	return &cp
}

// HostKeysForInstance returns the instance-scoped SSH host-key verifier for
// externalID, enforcing replicated TOFU verification.
func (d *Driver) HostKeysForInstance(externalID string) provision.HostKeyStore {
	return &instanceHostKeyVerifier{
		externalID: externalID,
		store:      d.hostKeys,
		legacy:     d.legacyKeys,
	}
}

// ValidateLegacyHostKeys reports any load/parse error from the legacy
// compshare-hostkeys.json file without writing to the database.
func (d *Driver) ValidateLegacyHostKeys() error {
	return d.legacyKeys.validate()
}

// ImportLegacyHostKeys imports matched entries from legacy
// compshare-hostkeys.json into the replicated host-key store.
func (d *Driver) ImportLegacyHostKeys() (int, int, error) {
	return d.legacyKeys.importInto(d.hostKeys)
}
