package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// errLaunchConfigNormalizationRequired signals that at least one stored
// deployment is valid but not yet in this build's canonical launch
// configuration shape. Unreadable/corrupt rows return a parse error instead
// and never match this sentinel.
var errLaunchConfigNormalizationRequired = errors.New("requires launch configuration normalization")

// NormalizeLaunchConfigs brings every stored deployment to this build's
// canonical launch configuration shape. It is the shared entry point used by
// single-server startup and offline `gpuworks migrate`.
func NormalizeLaunchConfigs(st *store.Store) error {
	return normalizeLaunchConfigs(st)
}

// normalizeLaunchConfigs brings every stored deployment to the shape the write
// boundary now produces: one complete launch configuration, the user's residual
// arguments, and a catalog snapshot holding only the template's residual.
//
// Rows written before that boundary existed hold the same launch described in
// up to three places at once, and the reader that merged them is gone. Doing
// this once at startup means nothing downstream has to know that two shapes
// ever existed. It runs on every boot and is idempotent, so a row it already
// rewrote is left untouched.
//
// It lives here rather than in store because the merge rules belong to the
// deploy package and store must not depend on a domain package. A failure
// aborts startup: serving from rows whose configuration could not be read would
// mean launching engines with arguments nobody can account for.
func normalizeLaunchConfigs(st *store.Store) error {
	_, err := normalizeLaunchConfigsOnLeader(context.Background(), st, "")
	return err
}

// normalizeLaunchConfigsOnLeader computes every deployment row whose stored
// launch configuration differs from this build's canonical form and applies
// all updates in one atomic transaction confined to the database leader.
// When requiredPhase is non-empty, the transaction also verifies
// maintenance_phase.phase equals requiredPhase before writing.
func normalizeLaunchConfigsOnLeader(ctx context.Context, st *store.Store, requiredPhase string) (int, error) {
	updates, err := planLaunchConfigNormalization(st)
	if err != nil || len(updates) == 0 {
		return 0, err
	}
	if err := st.UpdateDeploymentLaunchConfigsOnLeader(ctx, updates, requiredPhase); err != nil {
		return 0, fmt.Errorf("launch configuration normalization: %w", err)
	}
	return len(updates), nil
}

// requireNormalizedLaunchConfigs is the read-only counterpart for a cluster
// member preparing a business generation. It refuses to assemble while any row
// still awaits normalization by the database leader (ADR 0151 decision 6).
func requireNormalizedLaunchConfigs(st *store.Store) error {
	updates, err := planLaunchConfigNormalization(st)
	if err != nil {
		return err
	}
	if len(updates) > 0 {
		return fmt.Errorf("deployment %d %w", updates[0].ID, errLaunchConfigNormalizationRequired)
	}
	return nil
}

func planLaunchConfigNormalization(st *store.Store) ([]store.DeploymentLaunchConfigUpdate, error) {
	deployments, err := st.ListDeployments()
	if err != nil {
		return nil, fmt.Errorf("list deployments for launch configuration normalization: %w", err)
	}
	var updates []store.DeploymentLaunchConfigUpdate
	for index := range deployments {
		dep := &deployments[index]
		snapshot, hasSnapshot, templateArgs, err := launchConfigSnapshot(dep.CatalogSelectionSnapshot)
		if err != nil {
			return nil, fmt.Errorf("deployment %d catalog selection snapshot: %w", dep.ID, err)
		}
		out, changed, err := deploy.NormalizeStoredLaunchConfig(deploy.StoredLaunchConfig{
			Engine:          dep.Engine,
			QuickParamsJSON: dep.QuickParams,
			ExtraArgsText:   dep.ExtraArgs,
			TemplateArgs:    templateArgs,
		})
		if err != nil {
			return nil, fmt.Errorf("deployment %d launch configuration: %w", dep.ID, err)
		}
		if !changed {
			continue
		}
		snapshotJSON := dep.CatalogSelectionSnapshot
		if hasSnapshot {
			if err := snapshot.SetTemplateArgs(out.TemplateArgs); err != nil {
				return nil, fmt.Errorf("deployment %d catalog selection snapshot: %w", dep.ID, err)
			}
			encoded, err := snapshot.Encode()
			if err != nil {
				return nil, fmt.Errorf("deployment %d catalog selection snapshot: %w", dep.ID, err)
			}
			snapshotJSON = string(encoded)
		}
		updates = append(updates, store.DeploymentLaunchConfigUpdate{
			ID:                      dep.ID,
			QuickParamsJSON:         out.QuickParamsJSON,
			ExtraArgs:               out.ExtraArgsText,
			SnapshotJSON:            snapshotJSON,
			ExpectedQuickParamsJSON: dep.QuickParams,
			ExpectedExtraArgs:       dep.ExtraArgs,
			ExpectedSnapshotJSON:    dep.CatalogSelectionSnapshot,
		})
	}
	return updates, nil
}

// launchConfigSnapshot reads a catalog selection snapshot and the template
// arguments it carries. The snapshot holds far more than the launch
// configuration, so it is carried as the stored document and only the one field
// this normalizer owns is replaced (deploy.CatalogSelection.SetTemplateArgs).
// The second result says whether the row had a snapshot at all.
func launchConfigSnapshot(raw string) (deploy.CatalogSelection, bool, []string, error) {
	if strings.TrimSpace(raw) == "" {
		return deploy.CatalogSelection{}, false, nil, nil
	}
	snapshot, err := deploy.DecodeCatalogSelection([]byte(raw))
	if err != nil {
		return deploy.CatalogSelection{}, false, nil, err
	}
	return snapshot, true, snapshot.ExtraArgs, nil
}
