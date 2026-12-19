package store

import "gorm.io/gorm"

// createProviderSSHHostKeys creates provider_ssh_host_keys for replicated
// cloud-provider SSH host key pins (ADR 0120 decision 9, GWKS-832).
func createProviderSSHHostKeys(db *gorm.DB) error {
	return db.AutoMigrate(&ProviderSSHHostKey{})
}
