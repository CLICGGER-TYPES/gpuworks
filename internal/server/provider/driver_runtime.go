package provider

import (
	"errors"
	"sort"

	"gpuworks.ai/gpuworks/internal/server/provision"
	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
)

// DriverHost is what the application's store offers a driver being bound: the
// store a driver keeps its own rows and node lookups in. *store.Store is one,
// and a nil one offers no store.
type DriverHost interface {
	CloudDriverRepo() cloudstore.DriverStore
}

// DriverFactory optionally constructs a driver with application-owned
// dependencies. The registered prototype must not retain these dependencies:
// multiple servers in one process must have independent driver state.
type DriverFactory interface {
	NewDriver(DriverHost, *Service, provision.Installer) Driver
}

// ConfigureDrivers binds registered drivers to this service before serving
// requests. Existing app-local overrides are preserved. Drivers without a
// factory retain their existing registration behavior.
func (s *Service) ConfigureDrivers(installer provision.Installer) {
	var hostKeys InstanceHostKeyStore
	if s.store != nil {
		hostKeys = NewStoreInstanceHostKeys(s.store)
	}
	for _, name := range Names() {
		if _, configured := s.drivers[name]; configured {
			continue
		}
		driver, _ := Get(name)
		if factory, ok := driver.(DriverFactory); ok {
			driver = factory.NewDriver(s.store, s, installer)
		}
		if user, ok := driver.(InstanceHostKeyUser); ok && hostKeys != nil {
			driver = s.hostKeyDrivers.bind(name, user, hostKeys, s.dataDir)
		}
		s.SetDriver(driver)
	}
}

// ImportLegacyHostKeys eagerly imports any legacy member-local host-key files
// into the replicated database for configured drivers that support it.
func (s *Service) ImportLegacyHostKeys() error {
	var errs []error
	for _, name := range s.configuredDriverNames() {
		importer, ok := s.drivers[name].(LegacyHostKeyImporter)
		if !ok {
			continue
		}
		if _, _, err := importer.ImportLegacyHostKeys(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) configuredDriverNames() []string {
	names := make([]string, 0, len(s.drivers))
	for name := range s.drivers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
