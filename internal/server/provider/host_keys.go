package provider

import (
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// InstanceHostKeyStore persists and verifies trusted SSH host key fingerprints
// in the replicated database, keyed by cloud provider kind and vendor instance
// ID (ADR 0120 decision 9, GWKS-832).
type InstanceHostKeyStore interface {
	// LookupHostKey returns the trusted fingerprint for (providerKind,
	// externalID). found is false with nil err when no key has been trusted yet.
	LookupHostKey(providerKind, externalID string) (fingerprint string, found bool, err error)
	// TrustHostKey records fingerprint for (providerKind, externalID) if no pin
	// exists yet, and always returns the committed fingerprint without
	// overwriting an existing pin. created is true only when this call recorded
	// the pin.
	TrustHostKey(providerKind, externalID, fingerprint, endpoint string) (committed string, created bool, err error)
	// InstanceExternalIDsForEndpoint returns the distinct external IDs of known
	// instances for providerKind whose recorded SSH endpoint matches host:port.
	InstanceExternalIDsForEndpoint(providerKind, endpoint string) ([]string, error)
}

// InstanceHostKeyUser is an optional interface implemented by provider drivers
// that persist trusted SSH host keys in the replicated database. The returned
// driver must not mutate the registered prototype so multiple servers in one
// process keep independent state.
type InstanceHostKeyUser interface {
	WithHostKeyStore(hostKeys InstanceHostKeyStore, legacyDataDir string) Driver
	// RebindHostKeyStore returns a driver copy bound to hostKeys while sharing
	// this driver's synchronized legacy host-key handle across a Service and
	// its WithStore views (such as provSvc and termProvSvc in HA mode).
	RebindHostKeyStore(hostKeys InstanceHostKeyStore) Driver
}

// InstanceHostKeyProvider is an optional interface implemented by provider
// drivers that provide an instance-scoped provision.HostKeyStore for SSH
// precheck and install.
type InstanceHostKeyProvider interface {
	HostKeysForInstance(externalID string) provision.HostKeyStore
}

// LegacyHostKeyImporter is an optional interface implemented by provider
// drivers that can validate and eagerly import legacy member-local host-key
// files into the replicated database.
type LegacyHostKeyImporter interface {
	ValidateLegacyHostKeys() error
	ImportLegacyHostKeys() (imported int, pending int, err error)
}

// sharedHostKeyDrivers keeps one loaded legacy host-key handle per driver name
// across a Service and any WithStore views created from it, so API handlers and
// leader-term workers stay synchronized without sharing global prototype state.
type sharedHostKeyDrivers struct {
	mu      sync.Mutex
	drivers map[string]InstanceHostKeyUser
}

func newSharedHostKeyDrivers() *sharedHostKeyDrivers {
	return &sharedHostKeyDrivers{drivers: map[string]InstanceHostKeyUser{}}
}

func (h *sharedHostKeyDrivers) bind(name string, proto InstanceHostKeyUser, hostKeys InstanceHostKeyStore, dataDir string) Driver {
	if h == nil {
		return proto.WithHostKeyStore(hostKeys, dataDir)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.drivers[name]; ok {
		return existing.RebindHostKeyStore(hostKeys)
	}
	bound := proto.WithHostKeyStore(hostKeys, dataDir)
	if shared, ok := bound.(InstanceHostKeyUser); ok {
		h.drivers[name] = shared
	}
	return bound
}

// SetDataDir records this server's data directory for drivers that read legacy
// data-dir compatibility files before ConfigureDrivers runs.
func (s *Service) SetDataDir(dir string) {
	s.dataDir = strings.TrimSpace(dir)
}

// ValidateLegacyHostKeys reports any load/parse errors from legacy
// member-local host-key files without writing to the database.
func (s *Service) ValidateLegacyHostKeys() error {
	var errs []error
	for _, name := range s.configuredDriverNames() {
		importer, ok := s.drivers[name].(LegacyHostKeyImporter)
		if !ok {
			continue
		}
		if err := importer.ValidateLegacyHostKeys(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// storeInstanceHostKeys adapts *store.Store to InstanceHostKeyStore.
type storeInstanceHostKeys struct {
	store *store.Store
}

// NewStoreInstanceHostKeys wraps st as a replicated InstanceHostKeyStore.
func NewStoreInstanceHostKeys(st *store.Store) InstanceHostKeyStore {
	return &storeInstanceHostKeys{store: st}
}

func (s *storeInstanceHostKeys) LookupHostKey(providerKind, externalID string) (string, bool, error) {
	row, err := s.store.ProviderSSHHostKeyByInstance(providerKind, externalID)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return row.Fingerprint, true, nil
}

func (s *storeInstanceHostKeys) TrustHostKey(providerKind, externalID, fingerprint, endpoint string) (string, bool, error) {
	return s.store.TrustProviderSSHHostKey(providerKind, externalID, fingerprint, endpoint)
}

func (s *storeInstanceHostKeys) InstanceExternalIDsForEndpoint(providerKind, endpoint string) ([]string, error) {
	target := strings.TrimSpace(endpoint)
	if target == "" {
		return nil, nil
	}
	rows, err := s.store.ProviderInstancesByKind(providerKind)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var ids []string
	for _, row := range rows {
		extID := strings.TrimSpace(row.ExternalID)
		if extID == "" || seen[extID] {
			continue
		}
		if providerInstanceMatchesEndpoint(row, target) {
			seen[extID] = true
			ids = append(ids, extID)
		}
	}
	return ids, nil
}

func providerInstanceMatchesEndpoint(row store.ProviderInstance, target string) bool {
	if host := strings.TrimSpace(row.PublicIP); host != "" {
		port := row.SSHPort
		if port <= 0 {
			port = 22
		}
		if net.JoinHostPort(host, strconv.Itoa(port)) == target {
			return true
		}
	}
	if strings.TrimSpace(row.SSHConnections) == "" {
		return false
	}
	var conns []SSHConnection
	if err := json.Unmarshal([]byte(row.SSHConnections), &conns); err != nil {
		return false
	}
	for _, conn := range conns {
		if !IsSSHConnection(conn) {
			continue
		}
		host := strings.TrimSpace(conn.Host)
		if host == "" {
			continue
		}
		port := conn.Port
		if port <= 0 {
			port = 22
		}
		if net.JoinHostPort(host, strconv.Itoa(port)) == target {
			return true
		}
	}
	return false
}
