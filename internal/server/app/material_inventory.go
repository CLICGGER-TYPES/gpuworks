//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// MaterialFile is a local source. Its digest describes bytes on this member;
// listing it does not prove that another member has received those bytes.
type MaterialFile struct {
	Class  MaterialClass
	Path   string
	SHA256 string
	// Bytes is the length of the bytes SHA256 was computed over. A secret
	// class has no canonical copy to take the manifest's length from (ADR
	// 0148 decision 1), so the manifest takes it from here.
	Bytes int64
	// ScanSize and ScanModTime are what the scan saw when it hashed the
	// file. They are diagnostics only: when the bytes copied later no
	// longer match SHA256, they show whether the file changed in between.
	ScanSize    int64
	ScanModTime time.Time
}

type MaterialInventory struct {
	Classes []MaterialClass
	Files   []MaterialFile
	// Pending lists the data-directory-relative paths of references this
	// member has not received yet. No published manifest of this member
	// covers them; whether another member's publication does is the
	// readiness proof's question, not the scan's (ADR 0095).
	Pending []string
	// UnmanagedTokenizerRuns lists the server-origin benchmark runs whose
	// tokenizer names a file that is not shaped like one a server keeps: bad
	// data the create endpoint now refuses. They are not material and not a
	// verdict, only reported (ADR 0095, addendum of 2026-12-05).
	UnmanagedTokenizerRuns []uint
	// RowFaults lists the replicated rows left out for what the row alone
	// says (material_rows.go). They are not a verdict on this member, only
	// reported (ADR 0095 decision 12).
	RowFaults []MaterialRowFault
}

// CheckCoverage rejects a transfer or archive plan that omitted a required
// class. Empty classes must still be explicitly covered, since a later write
// can add a reference without changing the transfer implementation.
func (i MaterialInventory) CheckCoverage(covered []MaterialClass) error {
	known := make(map[MaterialClass]bool, len(requiredMaterialClasses))
	for _, class := range requiredMaterialClasses {
		known[class] = true
	}
	seen := make(map[MaterialClass]bool, len(covered))
	for _, class := range covered {
		if !known[class] || seen[class] {
			return fmt.Errorf("invalid material coverage class %q", class)
		}
		seen[class] = true
	}
	for _, class := range i.Classes {
		if !known[class] || !seen[class] {
			return fmt.Errorf("required material class %q is not covered", class)
		}
	}
	for _, class := range requiredMaterialClasses {
		if !seen[class] {
			return fmt.Errorf("required material class %q is not covered", class)
		}
	}
	return nil
}

// InspectRequiredMaterials reads database references and the managed data
// directory. Missing or unreadable referenced bytes fail the entire scan;
// callers must not treat a partial result as a replication or backup plan.
// Referenced files that are absent do not stop the scan: it reads on and
// fails with all of them (materialsMissingError).
func InspectRequiredMaterials(ctx context.Context, dataDir string, st *store.Store) (MaterialInventory, error) {
	return inspectMaterials(ctx, dataDir, "", st, false)
}

// inspectTrustRootMaterials is InspectRequiredMaterials over the trust-root
// classes only, the files a material manifest lists (ADR 0148 decision 2):
// it reads no data-class row and hashes no data-class file. Classes still
// lists every class.
func inspectTrustRootMaterials(ctx context.Context, dataDir string, st *store.Store) (MaterialInventory, error) {
	return inspectMaterials(ctx, dataDir, "", st, true)
}

// inspectRequiredMaterials is InspectRequiredMaterials over files that a
// member will serve from served once dataDir takes that name, as a restore
// stages them: a reference by full path below served is read at the same
// place below dataDir. An empty served is dataDir itself.
func inspectRequiredMaterials(ctx context.Context, dataDir, served string, st *store.Store) (MaterialInventory, error) {
	return inspectMaterials(ctx, dataDir, served, st, false)
}

// inspectMaterials is inspectRequiredMaterials, over the trust-root classes
// only when trustRoots is set.
func inspectMaterials(ctx context.Context, dataDir, served string, st *store.Store, trustRoots bool) (MaterialInventory, error) {
	if st == nil || dataDir == "" {
		return MaterialInventory{}, errors.New("material inventory requires a store and data directory")
	}
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return MaterialInventory{}, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return MaterialInventory{}, err
	}
	reference := func(ref string) string { return ref }
	if served != "" {
		reference = func(ref string) string {
			if !filepath.IsAbs(ref) {
				return ref
			}
			rel, err := filepath.Rel(served, filepath.Clean(ref))
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return ref
			}
			return filepath.Join(root, rel)
		}
	}
	result := MaterialInventory{Classes: append([]MaterialClass(nil), requiredMaterialClasses...)}
	var missing []MaterialFile
	absent := func(class MaterialClass, path string) {
		if rel, err := filepath.Rel(root, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			path = filepath.ToSlash(rel)
		}
		missing = append(missing, MaterialFile{Class: class, Path: path})
	}
	// contained is containedMaterialPath that records a reference with
	// nothing at its path as absent and answers no path for it.
	contained := func(class MaterialClass, dir, ref string) (string, error) {
		path, err := containedMaterialPath(dir, ref)
		if !errors.Is(err, os.ErrNotExist) {
			return path, err
		}
		lexical, lexicalErr := lexicalMaterialPath(dir, ref)
		if lexicalErr != nil {
			return "", lexicalErr
		}
		// A dangling link, at the path or above it, is not an absence.
		if _, err := os.Lstat(lexical); !errors.Is(err, os.ErrNotExist) {
			return "", errors.New("material reference traverses a symbolic link")
		}
		if parent, err := filepath.EvalSymlinks(filepath.Dir(lexical)); err == nil && parent != filepath.Dir(lexical) {
			return "", errors.New("material reference traverses a symbolic link")
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		absent(class, lexical)
		return "", nil
	}
	add := func(class MaterialClass, path string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			absent(class, path)
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s material is unavailable: %w", class, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s material is not a regular file", class)
		}
		digest, hashed, err := hashMaterialFileCounting(ctx, path)
		if err != nil {
			return fmt.Errorf("read %s material: %w", class, err)
		}
		result.Files = append(result.Files, MaterialFile{Class: class, Path: path, SHA256: digest, Bytes: hashed, ScanSize: info.Size(), ScanModTime: info.ModTime()})
		return nil
	}
	addTree := func(class MaterialClass, path string) error {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s material root is not a directory", class)
		}
		return filepath.WalkDir(path, func(file string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			if class == MaterialMemberIdentity && (strings.HasSuffix(entry.Name(), ".lock") || entry.Name() == ".pending") {
				return nil
			}
			// A file is material of this class only when the most specific
			// registered path says so: the transport policy and its writer's
			// temporary files are derived trust roots, never replicated or
			// compared (ADR 0148 decision 3, GWKS-1092).
			if !registeredMaterialOf(root, file, class) {
				return nil
			}
			return add(class, file)
		})
	}
	// Each class is read by its own scan, in the registry's class order; a
	// class without a scan is an error, not a silent gap (ADR 0120 decision 7).
	classRoot := func(class MaterialClass) string {
		dir, _ := memberdata.ClassDir(class)
		return filepath.Join(root, filepath.FromSlash(dir))
	}
	artifactRoot := classRoot(MaterialBenchmarkDetail)
	scans := map[MaterialClass]func() error{
		// Runtime assets are read with the catalog package that holds them.
		MaterialRuntimeAsset: func() error { return nil },
	}
	scans[MaterialMasterSecret] = func() error {
		for _, p := range memberdata.ClassPaths(MaterialMasterSecret) {
			if err := add(MaterialMasterSecret, filepath.Join(root, filepath.FromSlash(p.Name))); err != nil {
				return err
			}
		}
		return nil
	}
	scans[MaterialMemberIdentity] = func() error {
		// The seed and joined member use different identity layouts. Both are
		// necessary when present; a cluster identity with neither is incomplete.
		identityPresent := false
		for _, p := range memberdata.ClassPaths(MaterialMemberIdentity) {
			path := filepath.Join(root, filepath.FromSlash(strings.TrimSuffix(p.Name, "/")))
			if _, err := os.Lstat(path); err == nil {
				identityPresent = true
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			} else if !p.Dir() {
				continue
			}
			if p.Dir() {
				if err := addTree(MaterialMemberIdentity, path); err != nil {
					return err
				}
			} else if err := add(MaterialMemberIdentity, path); err != nil {
				return err
			}
		}
		if _, err := st.ClusterIdentity(ctx); err == nil && !identityPresent {
			return errors.New("cluster identity has no local identity materials")
		} else if err != nil && !errors.Is(err, store.ErrClusterNotInitialized) {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	}
	scans[MaterialCatalogPackage] = func() error {
		digests, faults, err := catalogPackageMaterialDigests(ctx, st)
		if err != nil {
			return err
		}
		result.RowFaults = append(result.RowFaults, faults...)
		packageRoot := classRoot(MaterialCatalogPackage)
		var cache *packages.Store
		if len(digests) != 0 {
			info, err := os.Lstat(packageRoot)
			switch {
			case errors.Is(err, os.ErrNotExist):
				for _, digest := range digests {
					absent(MaterialCatalogPackage, filepath.Join(packageRoot, digest))
				}
				digests = nil
			case err != nil || !info.IsDir():
				return errors.New("referenced catalog package root is unavailable")
			default:
				cache, err = packages.New(packageRoot)
				if err != nil {
					return err
				}
			}
		}
		for _, digest := range digests {
			packageDir := filepath.Join(packageRoot, digest)
			if _, err := os.Lstat(packageDir); errors.Is(err, os.ErrNotExist) {
				absent(MaterialCatalogPackage, packageDir)
				continue
			}
			if _, err := cache.LoadContext(ctx, digest); err != nil {
				return fmt.Errorf("catalog package %s is unavailable: %w", digest, err)
			}
			if err := addTree(MaterialCatalogPackage, packageDir); err != nil {
				return err
			}
			// Runtime assets live inside package digests, but are a separate
			// consumer contract: an archive or receiver cannot silently drop them.
			if err := filepath.WalkDir(packageDir, func(path string, entry fs.DirEntry, walkErr error) error {
				if walkErr != nil || entry.IsDir() {
					return walkErr
				}
				rel, err := filepath.Rel(packageDir, path)
				if err != nil {
					return err
				}
				if strings.Contains(filepath.ToSlash(rel), "/assets/") {
					return add(MaterialRuntimeAsset, path)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}
	scans[MaterialOfflineImage] = func() error {
		images, faults, err := offlineImageMaterialRows(ctx, st)
		if err != nil {
			return err
		}
		result.RowFaults = append(result.RowFaults, faults...)
		seenImages := make(map[string]MaterialFile, len(images))
		for _, image := range images {
			path, err := contained(MaterialOfflineImage, classRoot(MaterialOfflineImage), reference(image.OfflineBlobPath))
			if err != nil {
				return fmt.Errorf("%s material: %w", MaterialOfflineImage, err)
			}
			if path == "" {
				continue
			}
			file, exists := seenImages[path]
			if !exists {
				listed := len(result.Files)
				if err := add(MaterialOfflineImage, path); err != nil {
					return err
				}
				if len(result.Files) == listed {
					continue // removed since it was resolved; recorded as absent
				}
				file = result.Files[len(result.Files)-1]
				seenImages[path] = file
			}
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() || info.Size() != image.OfflineBlobBytes || file.SHA256 != image.OfflineBlobSHA256 {
				return errors.New("offline image material differs from the current catalog record")
			}
		}
		return nil
	}
	scans[MaterialBenchmarkInput] = func() error {
		runs, err := benchmarkTokenizerMaterialRows(ctx, st)
		if err != nil {
			return err
		}
		for _, run := range runs {
			// Only a server-origin reference shaped like a tokenizer a server
			// keeps is material. The engine, a repository, whatever a node reads
			// and a path no server wrote are not: what follows from the replicated
			// row alone is the same on every member, so it is no verdict on one
			// (ADR 0095, addendum of 2026-12-05). A managed reference keeps every
			// check.
			file, named := benchrun.TokenizerFileRef(run.TokenizerRef)
			if !named {
				continue
			}
			if !benchrun.ManagedTokenizerRef(file, run.LoadOrigin) {
				if benchrun.ServerReadsTokenizer(run.LoadOrigin) {
					result.UnmanagedTokenizerRuns = append(result.UnmanagedTokenizerRuns, run.ID)
				}
				continue
			}
			ref := reference(file)
			if name, ok := benchrun.ArtifactTokenizerName(file); ok {
				ref = name
			}
			path, err := contained(MaterialBenchmarkInput, artifactRoot, ref)
			if err != nil {
				return fmt.Errorf("%s material: %w", MaterialBenchmarkInput, err)
			}
			if path == "" {
				continue
			}
			if err := add(MaterialBenchmarkInput, path); err != nil {
				return err
			}
		}
		// Upload returns a reference before any benchmark run uses it. Preserve
		// these accepted inputs as well, tiktoken vocabularies as tokenizer.json
		// files (ADR 0120 decision 2.2); duplicate paths are removed below.
		if entries, err := os.ReadDir(artifactRoot); err == nil {
			for _, entry := range entries {
				if name := entry.Name(); strings.HasPrefix(name, "tokenizer-") && (strings.HasSuffix(name, ".json") || strings.HasSuffix(name, benchrun.TiktokenExtension)) {
					if err := add(MaterialBenchmarkInput, filepath.Join(artifactRoot, entry.Name())); err != nil {
						return err
					}
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	scans[MaterialBenchmarkDetail] = func() error {
		points, faults, err := benchmarkDetailMaterialRows(ctx, st)
		if err != nil {
			return err
		}
		result.RowFaults = append(result.RowFaults, faults...)
		for _, point := range points {
			// A detail file reaches the other members after its reference does,
			// like a logo: absent here, it is pending replication (ADR 0095
			// decision 13). The reference is the name it resolved to, read in
			// this member's artifact directory also under restore staging
			// (ADR 0095 decision 18).
			detail := point.DetailPath
			pending, err := pendingMaterialReference(root, artifactRoot, detail)
			if err != nil {
				return fmt.Errorf("%s material: %w", MaterialBenchmarkDetail, err)
			}
			if pending != "" {
				result.Pending = append(result.Pending, pending)
				continue
			}
			path, err := containedMaterialPath(artifactRoot, detail)
			if err != nil {
				return fmt.Errorf("%s material: %w", MaterialBenchmarkDetail, err)
			}
			if err := add(MaterialBenchmarkDetail, path); err != nil {
				return err
			}
		}
		return nil
	}
	scans[MaterialModelLogo] = func() error {
		models, faults, err := modelLogoMaterialRows(ctx, st)
		if err != nil {
			return err
		}
		result.RowFaults = append(result.RowFaults, faults...)
		for _, model := range models {
			logo := reference(model.LogoPath)
			pending, err := pendingMaterialReference(root, classRoot(MaterialModelLogo), logo)
			if err != nil {
				return fmt.Errorf("%s material: %w", MaterialModelLogo, err)
			}
			if pending != "" {
				result.Pending = append(result.Pending, pending)
				continue
			}
			path, err := containedMaterialPath(classRoot(MaterialModelLogo), logo)
			if err != nil {
				return fmt.Errorf("%s material: %w", MaterialModelLogo, err)
			}
			if err := add(MaterialModelLogo, path); err != nil {
				return err
			}
		}
		return nil
	}
	scans[MaterialBatchFile] = func() error {
		// A batch file this member has not received is pending, as a logo is: its
		// row was committed once a majority held its bytes, and this member may
		// be outside that majority (ADR 0120 decision 1.2).
		batchFiles, faults, err := batchFileMaterialDigests(ctx, st)
		if err != nil {
			return err
		}
		result.RowFaults = append(result.RowFaults, faults...)
		segFiles, segFaults, err := batchResultSegmentDigests(ctx, st)
		if err != nil {
			return err
		}
		result.RowFaults = append(result.RowFaults, segFaults...)
		batchRoot := classRoot(MaterialBatchFile)
		for _, file := range append(batchFiles, segFiles...) {
			pending, err := pendingMaterialReference(root, batchRoot, file.ID)
			if err != nil {
				return fmt.Errorf("%s material: %w", MaterialBatchFile, err)
			}
			if pending != "" {
				result.Pending = append(result.Pending, pending)
				continue
			}
			path, err := containedMaterialPath(batchRoot, file.ID)
			if err != nil {
				return fmt.Errorf("%s material: %w", MaterialBatchFile, err)
			}
			if err := add(MaterialBatchFile, path); err != nil {
				return err
			}
		}
		return nil
	}
	scans[MaterialSSHHostKeys] = func() error {
		// No row names the SSH host pins (the installer's and each cloud
		// provider's, memberdata.ClassPaths), so their absence is not a missing
		// reference: a member without the file trusts on first use again (and
		// pins are not checked while host-key verification is off). A cluster
		// backup's manifest records that the file was there; a restore requires
		// every entry its manifest lists.
		for _, pins := range memberdata.ClassPaths(MaterialSSHHostKeys) {
			path := filepath.Join(root, filepath.FromSlash(pins.Name))
			if _, err := os.Lstat(path); err == nil {
				if err := add(MaterialSSHHostKeys, path); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	scans[MaterialAgentOverride] = func() error {
		if err := addTree(MaterialAgentOverride, classRoot(MaterialAgentOverride)); err != nil {
			return err
		}
		return nil
	}
	for _, class := range requiredMaterialClasses {
		scan, ok := scans[class]
		if !ok {
			return MaterialInventory{}, fmt.Errorf("material class %q has no inventory scan", class)
		}
		tier, ok := memberdata.TierOf(class)
		if !ok {
			return MaterialInventory{}, fmt.Errorf("material class %q has no tier", class)
		}
		if trustRoots && tier != memberdata.TierTrustRoot {
			continue
		}
		if err := scan(); err != nil {
			return MaterialInventory{}, err
		}
	}
	if len(missing) != 0 {
		sort.Slice(missing, func(a, b int) bool { return missing[a].Path < missing[b].Path })
		missing = slices.CompactFunc(missing, func(a, b MaterialFile) bool { return a.Path == b.Path })
		return MaterialInventory{}, &materialsMissingError{files: missing}
	}
	sort.Slice(result.Files, func(a, b int) bool {
		if result.Files[a].Class != result.Files[b].Class {
			return result.Files[a].Class < result.Files[b].Class
		}
		return result.Files[a].Path < result.Files[b].Path
	})
	files := result.Files[:0]
	for _, file := range result.Files {
		if len(files) == 0 || files[len(files)-1].Class != file.Class || files[len(files)-1].Path != file.Path {
			files = append(files, file)
		}
	}
	result.Files = files
	slices.Sort(result.Pending)
	result.Pending = slices.Compact(result.Pending)
	return result, nil
}

// registeredMaterialOf reports whether file, under root, is material of
// class by the most specific registered path that covers it. Runtime assets
// sit inside catalog packages, so a catalog scan also takes them.
func registeredMaterialOf(root, file string, class MaterialClass) bool {
	rel, err := filepath.Rel(root, file)
	if err != nil {
		return false
	}
	p, ok := memberdata.Lookup(filepath.ToSlash(rel))
	if !ok || p.Kind != memberdata.KindMaterial {
		return false
	}
	return p.Class == class || (class == MaterialCatalogPackage && p.Class == MaterialRuntimeAsset)
}
