package store

import "gorm.io/gorm"

// Adding the empty tables leaves old installations compatible. The first
// managed write records a core marker in the same transaction as the spec.
const communityCatalogMarker = "community_catalog"

// This migration does not rebuild inference_specs or reinterpret user rows.
// The copy pointer and private ancestry must remain inside their owner scope.
func communityCatalogSchema() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS community_copies (
			copy_id TEXT PRIMARY KEY NOT NULL, hub_id TEXT NOT NULL, plan_id TEXT NOT NULL,
			publisher_id TEXT NOT NULL, publisher_kind TEXT NOT NULL CHECK (publisher_kind IN ('official','individual','organization')),
			template_id INTEGER NOT NULL REFERENCES inference_models(id),
			current_local_release_id INTEGER, revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
			UNIQUE (hub_id,plan_id), UNIQUE (copy_id,template_id),
			FOREIGN KEY (copy_id,current_local_release_id) REFERENCES community_releases(copy_id,id)
		)`,
		`CREATE TABLE IF NOT EXISTS community_releases (
			id INTEGER PRIMARY KEY AUTOINCREMENT, copy_id TEXT NOT NULL, release_id TEXT NOT NULL, version TEXT NOT NULL,
			template_id INTEGER NOT NULL, original_spec_name TEXT NOT NULL, local_spec_name TEXT NOT NULL,
			spec_source TEXT NOT NULL DEFAULT 'community' CHECK (spec_source='community'),
			received_file_sha TEXT NOT NULL, manifest_sha TEXT NOT NULL, package_digest TEXT NOT NULL,
			manifest BLOB NOT NULL, official_proof BLOB, created_at DATETIME NOT NULL,
			UNIQUE(copy_id,id), UNIQUE(copy_id,release_id), UNIQUE(template_id,local_spec_name),
			FOREIGN KEY(copy_id,template_id) REFERENCES community_copies(copy_id,template_id),
			FOREIGN KEY(template_id,spec_source,local_spec_name) REFERENCES inference_specs(model_id,source,name)
		)`,
		`CREATE TABLE IF NOT EXISTS community_sync (
			hub_id TEXT NOT NULL, stream TEXT NOT NULL CHECK (stream IN ('keys','index','revocations')),
			revision INTEGER NOT NULL CHECK (revision>0), digest TEXT NOT NULL, signed_bytes BLOB NOT NULL,
			verified_at DATETIME NOT NULL, expires_at DATETIME NOT NULL, PRIMARY KEY(hub_id,stream)
		)`,
		`CREATE TABLE IF NOT EXISTS private_origins (
			tenant_id INTEGER NOT NULL CHECK (tenant_id>0), owner_account_id INTEGER NOT NULL CHECK (owner_account_id>0),
			private_id INTEGER NOT NULL, parent_id INTEGER, local_release_id INTEGER NOT NULL REFERENCES community_releases(id),
			config_sha TEXT NOT NULL, remediation BLOB, PRIMARY KEY(tenant_id,owner_account_id,private_id),
			FOREIGN KEY(tenant_id,owner_account_id,parent_id) REFERENCES private_origins(tenant_id,owner_account_id,private_id)
		)`,
		`CREATE TABLE IF NOT EXISTS deployment_origins (
			tenant_id INTEGER NOT NULL CHECK (tenant_id>0), owner_account_id INTEGER NOT NULL CHECK (owner_account_id>0),
			deployment_id INTEGER NOT NULL, copy_id TEXT NOT NULL, local_release_id INTEGER NOT NULL, private_id INTEGER,
			effective_config_sha TEXT NOT NULL, effective_params BLOB NOT NULL, artifact_refs BLOB NOT NULL,
			PRIMARY KEY(tenant_id,deployment_id),
			FOREIGN KEY(copy_id,local_release_id) REFERENCES community_releases(copy_id,id),
			FOREIGN KEY(tenant_id,owner_account_id,private_id) REFERENCES private_origins(tenant_id,owner_account_id,private_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_deployment_origins_copy ON deployment_origins(tenant_id,copy_id,local_release_id)`,
		`CREATE TABLE IF NOT EXISTS community_operations (
			tenant_id INTEGER NOT NULL CHECK (tenant_id>0), owner_account_id INTEGER NOT NULL CHECK (owner_account_id>0),
			operation TEXT NOT NULL, object_id TEXT NOT NULL, idempotency_key TEXT NOT NULL, request_sha TEXT NOT NULL,
			ticket_hash TEXT UNIQUE, result BLOB NOT NULL, consumed_at DATETIME NOT NULL, expires_at DATETIME NOT NULL,
			PRIMARY KEY(tenant_id,owner_account_id,operation,object_id,idempotency_key)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_community_operations_expiry ON community_operations(expires_at)`,
	}
}

func addCommunityCatalog(db *gorm.DB) error {
	for _, statement := range communityCatalogSchema() {
		if err := db.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}

// Collection starts from shared versions. Tenant-first keys cannot answer
// whether a version is still pinned anywhere on the cluster.
func communityPinSchema() []string {
	return []string{
		"CREATE INDEX IF NOT EXISTS idx_community_stage_release ON community_operations(operation, object_id)",
		"CREATE INDEX IF NOT EXISTS idx_deployment_origin_release ON deployment_origins(local_release_id)",
		"CREATE INDEX IF NOT EXISTS idx_private_origin_release ON private_origins(local_release_id)",
	}
}

func addCommunityReleasePins(db *gorm.DB) error {
	for _, statement := range communityPinSchema() {
		if err := db.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}
