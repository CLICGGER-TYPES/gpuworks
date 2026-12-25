package store

import (
	"errors"
	"path/filepath"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

var ErrSharedStorageBoundary = errors.New("model directory overlaps a shared storage mount")

// RegisterLocalModel creates or updates a local model and its registered file
// atomically. The filesystem path is never moved or copied.
func (s *Store) RegisterLocalModel(m *Model, ref FileRef, path string, sizeBytes int64, createOnly bool) (*Model, *ModelFile, error) {
	return s.registerLocalModel(m, ref, path, sizeBytes, true, createOnly)
}

func (s *Store) RegisterLocalModelKeepingMetadata(m *Model, ref FileRef, path string, sizeBytes int64, createOnly bool) (*Model, *ModelFile, error) {
	return s.registerLocalModel(m, ref, path, sizeBytes, false, createOnly)
}

func (s *Store) registerLocalModel(m *Model, ref FileRef, path string, sizeBytes int64, updateMetadata, createOnly bool) (*Model, *ModelFile, error) {
	normalizeModelIdentity(m)
	ref = s.resolveRef(ref)
	storageID, nodeID := ref.StorageID, ref.NodeID
	var out Model
	var mf ModelFile
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if createOnly {
			// Recovery from the storage browser must not take over an existing
			// copy, even if its owner was registered after the directory was listed.
			if err := checkUnregisteredModelDirectory(tx, ref, path); err != nil {
				return err
			}
		}
		var existing Model
		err := modelIdentityQuery(tx, m).First(&existing).Error
		found := err == nil
		switch {
		case found:
			out = existing
		case errors.Is(err, gorm.ErrRecordNotFound):
			if err := tx.Create(m).Error; err != nil {
				return err
			}
			out = *m
		default:
			return err
		}
		ref.ModelID = out.ID
		release, err = s.modelFiles.acquire(ref, false)
		if err != nil {
			return err
		}
		fileErr := refQuery(tx, ref).First(&mf).Error
		if fileErr != nil && !errors.Is(fileErr, gorm.ErrRecordNotFound) {
			return fileErr
		}
		if mf.State == proto.MFDeleting {
			return ErrCacheDeletionPending
		}
		// Recovery can add a copy but cannot replace an existing model's
		// metadata. Ordinary registration may refresh it.
		if createOnly && found && existing.Arch != "" && m.Arch != "" && existing.Arch != m.Arch {
			return &ModelSourceIDTakenError{ModelID: existing.ID}
		}
		if found && !createOnly && updateMetadata {
			m.ID = existing.ID
			if err := tx.Model(&existing).Updates(map[string]any{
				"name": m.Name, "arch": m.Arch, "quant_label": m.QuantLabel,
				"weight_bytes": m.WeightBytes, "dtype": m.Dtype, "meta": m.Meta, "image_id": m.ImageID,
				"readme": m.README, "logo_path": m.LogoPath, "origin_created_at": m.OriginCreatedAt,
				"origin_updated_at": m.OriginUpdatedAt, "context_length": m.ContextLength, "precision": m.Precision,
			}).Error; err != nil {
				return err
			}
			if err := tx.First(&out, out.ID).Error; err != nil {
				return err
			}
		}
		if errors.Is(fileErr, gorm.ErrRecordNotFound) {
			mf = ModelFile{ModelID: out.ID, StorageID: storageID, NodeID: nodeID, Path: path, State: proto.MFRegistered, Acquisition: proto.ModelAcquireRegistered, SizeBytes: sizeBytes, Downloaded: sizeBytes}
			if err := tx.Create(&mf).Error; err != nil {
				return err
			}
		} else {
			if createOnly {
				return &ModelRegisteredError{Model: &out}
			}
			res := tx.Model(&mf).Where("state <> ?", proto.MFDeleting).Updates(map[string]any{"path": path, "state": proto.MFRegistered, "acquisition": proto.ModelAcquireRegistered, "size_bytes": sizeBytes, "downloaded": sizeBytes, "message": ""})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return ErrCacheDeletionPending
			}
		}
		return checkNodeDirectoryOverlap(tx, ref, path, mf.ID)
	})
	if err != nil {
		return nil, nil, err
	}
	s.Bus.PublishChange("model", uintKey(out.ID), "local_registered")
	s.publishModelFile(mf.ID, proto.MFRegistered)
	return &out, &mf, nil
}

func checkUnregisteredModelDirectory(tx *gorm.DB, ref FileRef, path string) error {
	var state StorageNodeState
	if err := tx.Where("storage_id = ? AND node_id = ?", ref.StorageID, ref.NodeID).First(&state).Error; err != nil {
		return err
	}
	if !localModelDirectoryPath(state.Path, path) {
		return ErrStateChanged
	}
	return nil
}

func localModelDirectoryPath(root, path string) bool {
	return filepath.IsAbs(root) && StoragePathWithin(root, path) && filepath.Clean(path) != filepath.Clean(root) &&
		filepath.Clean(path) != filepath.Join(root, proto.StorageFilesDir) &&
		!StoragePathWithin(filepath.Join(root, proto.StorageMetaDir), path)
}

// LocalModelDirectoryActions describes whether the browser can start model
// registration or manage an existing file. Registration still inspects the
// selected directory and checks ownership when it commits.
func (s *Store) LocalModelDirectoryActions(storageID, nodeID uint, dirs []string) (map[string]LocalModelDirectoryAction, error) {
	state, err := s.StorageNodeStateFor(storageID, nodeID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	actions := make(map[string]LocalModelDirectoryAction)
	for _, rel := range dirs {
		host, err := proto.JoinWithin(state.Path, rel)
		if err != nil || !localModelDirectoryPath(state.Path, host) {
			continue
		}
		actions[rel] = LocalModelDirectoryAction{RegisterPath: host}
	}
	if len(actions) == 0 {
		return actions, nil
	}
	db := s.reader()
	_, sharedRoots, err := nodeDirectoryRoots(db, nodeID, nil)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, 2*len(actions))
	for rel, action := range actions {
		if checkSharedStorageBoundary(sharedRoots, action.RegisterPath) != nil {
			delete(actions, rel)
			continue
		}
		paths = append(paths, rel, action.RegisterPath)
	}
	if len(paths) == 0 {
		return actions, nil
	}
	var rows []ModelFile
	if err := db.Select("id", "path").Where("storage_id = ? AND node_id = ? AND path IN ?", storageID, nodeID, paths).Order("id asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		rel := row.Path
		if filepath.IsAbs(rel) {
			rel, err = filepath.Rel(state.Path, rel)
			if err != nil {
				return nil, err
			}
		}
		rel = filepath.ToSlash(rel)
		if action, exists := actions[rel]; exists && action.FileID == 0 {
			actions[rel] = LocalModelDirectoryAction{FileID: row.ID}
		}
	}
	return actions, nil
}

type LocalModelDirectoryAction struct {
	FileID       uint
	RegisterPath string
}

// Registration also sees rows from other storages on this node. Each relative
// path belongs to its own reported root (the cache root for node cache rows).
// An unknown root cannot establish that two directories are disjoint.
func checkNodeDirectoryOverlap(tx *gorm.DB, ref FileRef, path string, exceptID uint) error {
	var copies []ModelFile
	if err := tx.Select("id", "model_id", "storage_id", "path").Where("node_id = ? AND path <> '' AND id <> ?", ref.NodeID, exceptID).Find(&copies).Error; err != nil {
		return err
	}
	rootIDs := []uint{ref.StorageID}
	for _, copy := range copies {
		if !filepath.IsAbs(copy.Path) {
			rootIDs = append(rootIDs, copy.StorageID)
		}
	}
	roots, sharedRoots, err := nodeDirectoryRoots(tx, ref.NodeID, rootIDs)
	if err != nil {
		return err
	}
	absolute := func(storageID uint, path string) (string, error) {
		if filepath.IsAbs(path) {
			return filepath.Clean(path), nil
		}
		if !filepath.IsAbs(roots[storageID]) {
			return "", ErrStateChanged
		}
		return proto.JoinWithin(roots[storageID], path)
	}
	// Shared library rows have no node ID. Protect the mount itself, including
	// unindexed subdirectories, before treating any path as a node copy.
	if len(sharedRoots) != 0 {
		target, err := absolute(ref.StorageID, path)
		if err != nil {
			return err
		}
		if err := checkSharedStorageBoundary(sharedRoots, target); err != nil {
			return err
		}
	}
	for _, copy := range copies {
		// Two relative paths on the same storage share a root even before the
		// first node status after an upgrade.
		a, b := filepath.Clean(path), filepath.Clean(copy.Path)
		if ref.StorageID != copy.StorageID || filepath.IsAbs(a) != filepath.IsAbs(b) {
			var err error
			if a, err = absolute(ref.StorageID, path); err != nil {
				return err
			}
			if b, err = absolute(copy.StorageID, copy.Path); err != nil {
				return err
			}
		}
		if StoragePathWithin(a, b) || StoragePathWithin(b, a) {
			return &ModelFilePathOccupiedError{StorageID: copy.StorageID, Path: b, ModelID: copy.ModelID}
		}
	}
	return nil
}

// Resolve only the node's relative paths and any applicable shared mount.
func nodeDirectoryRoots(tx *gorm.DB, nodeID uint, rootIDs []uint) (map[uint]string, []string, error) {
	rootIDs = sortedUnique(rootIDs)
	sharedTypes := []string{proto.StorageNFS, proto.StorageNFSCache, proto.StorageSharedDir}
	var states []struct {
		StorageID             uint
		Path, CachePath, Type string
	}
	if err := tx.Model(&StorageNodeState{}).
		Select("storage_node_states.storage_id, storage_node_states.path, storage_node_states.cache_path, storages.type").
		Joins("JOIN storages ON storages.id = storage_node_states.storage_id").
		Where("storage_node_states.node_id = ? AND (storages.type IN ? OR storage_node_states.storage_id IN ?)", nodeID, sharedTypes, rootIDs).
		Scan(&states).Error; err != nil {
		return nil, nil, err
	}
	var node Node
	if err := tx.Select("id", "labels").First(&node, nodeID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, err
	}
	labels, _ := NodeLabels(node.Labels)
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	scope := tx.Model(&Storage{}).Select("id").Where("type IN ? OR id IN ?", sharedTypes, rootIDs)
	query := tx.Where("storage_id IN (?)", scope)
	if len(keys) == 0 {
		query = query.Where("node_id = ?", nodeID)
	} else {
		query = query.Where("(node_id = ? OR (node_id = 0 AND label_key IN ?))", nodeID, keys)
	}
	var targets []StorageNode
	if err := query.Order("id asc").Find(&targets).Error; err != nil {
		return nil, nil, err
	}
	byStorage := map[uint][]StorageNode{}
	for _, target := range targets {
		byStorage[target.StorageID] = append(byStorage[target.StorageID], target)
	}
	ids := make([]uint, 0, len(byStorage))
	for id, own := range byStorage {
		own = canonicalStorageNodes(own)
		byStorage[id] = own
		if _, applies := effectiveStorage(Storage{}, own, nodeID, labels); applies {
			ids = append(ids, id)
		}
	}
	var configurations []Storage
	if err := tx.Select("id", "type", "path", "cache_path", "all_nodes").
		Where("(type IN ? OR id IN ?) AND (all_nodes = ? OR id IN ?)", sharedTypes, rootIDs, true, ids).
		Find(&configurations).Error; err != nil {
		return nil, nil, err
	}
	roots := make(map[uint]string, len(configurations))
	for _, state := range states {
		roots[state.StorageID] = state.Path
		if state.CachePath != "" {
			roots[state.StorageID] = state.CachePath
		}
	}
	var sharedRoots []string
	for _, config := range configurations {
		effective, _ := effectiveStorage(config, byStorage[config.ID], nodeID, labels)
		root := effective.Path
		if config.Type == proto.StorageNFSCache {
			root = effective.CachePath
		}
		if filepath.IsAbs(root) {
			roots[config.ID] = root
		}
		if proto.StorageShared(config.Type) && filepath.IsAbs(effective.Path) {
			sharedRoots = append(sharedRoots, effective.Path)
		}
	}
	for _, state := range states {
		if proto.StorageShared(state.Type) && filepath.IsAbs(state.Path) {
			sharedRoots = append(sharedRoots, state.Path)
		}
	}
	return roots, sharedRoots, nil
}

func checkSharedStorageBoundary(sharedRoots []string, target string) error {
	for _, root := range sharedRoots {
		if StoragePathWithin(root, target) || StoragePathWithin(target, root) {
			return ErrSharedStorageBoundary
		}
	}
	return nil
}
