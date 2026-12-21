package native

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Hard links and concurrent layers
//
// A tar hard link means "this name is another name for the file the archive
// created at <Linkname>". Applied one layer after another that is simple:
// the target is the layer's own file, and whatever a higher layer later does
// to the target path (replace it with a symlink, a regular file or a
// directory, hide it with a whiteout) cannot reach the link, which already
// holds the inode.
//
// With concurrent layers the target path is shared state. The link can
// observe the path after a higher layer has replaced it -- link(2) on a symlink
// links the symlink itself, so one image ended up with a self-referential
// symlink loop -- or the lower layer's copy was skipped entirely because a
// higher layer already owned the path, so no inode of the layer's own exists.
//
// The rule is therefore: a link takes the source content only from the layer
// that owns the source path (pathTable), and takes it under the path's shared
// lock so a higher layer cannot swap it mid-link. The link is created in a
// private staging directory first and only then renamed onto its target,
// which keeps source and target locks from ever being held together.
//
// When a higher layer already owns the source path, the layer's own bytes are
// gone, and are recovered by reading the layer a second time after its first
// pass (resolveShadowedLinks), extracting only the shadowed sources into the
// staging directory. Staging every shadowed file up front instead would cost
// I/O on every collision, though almost none are link sources; re-reading
// costs one more inflate of one layer, and only for a layer that really has
// such a link. Neither approach buffers layer content in memory. Replacing a
// path that has several names also unlinks it instead of truncating it in
// place (removeExisting), so names made earlier keep their content.
//
// Links whose source belongs to a lower layer than the link (not produced by
// Docker, which applies a layer to its own directory) keep the older
// behaviour: link now if the file is there, else retry against the finished
// tree in resolvePendingLinks.

// layerLinks is one layer's worker-local record of links that could not be
// made from the layer's own content during the first pass. It is normally
// empty.
type layerLinks struct {
	shadowed []shadowedLink
	// anchored holds the sources that already have an anchor (see
	// linkFromOwner), so a redefinition of the name later in the same layer
	// retires it.
	anchored map[string]struct{}
}

// forget retires the anchor of name: the layer's tar defines the path again,
// and links that follow must see the new definition.
func (l *layerLinks) forget(u *Unpacker, index int32, name string) {
	if _, ok := l.anchored[name]; !ok {
		return
	}
	delete(l.anchored, name)
	if stage, err := u.stageDir(); err == nil {
		_ = os.Remove(anchorPath(stage, index, name))
	}
}

// anchorPath names the staging copy of a layer's link source: the one inode
// every hard link to that source in that layer is made from, so the names
// share one inode no matter what happens to the source path in between.
func anchorPath(stage string, index int32, source string) string {
	sum := sha256.Sum256([]byte(source))
	return filepath.Join(stage, fmt.Sprintf("a%d", index), hex.EncodeToString(sum[:16]))
}

type shadowedLink struct {
	target string // root-relative path the link creates
	source string // root-relative path of the layer's file it names
}

// handleHardLink creates a hard link entry of layer index.
func (u *Unpacker) handleHardLink(header *tar.Header, name string, index int32, links *layerLinks) error {
	source, err := cleanEntryPath(header.Linkname)
	if err != nil {
		if errors.Is(err, errSkipEntry) {
			return nil
		}
		return err
	}
	if source == name {
		return nil
	}
	tmp, state, err := u.linkFromOwner(source, index, links)
	if err != nil {
		return err
	}
	switch state {
	case linkShadowed:
		links.shadowed = append(links.shadowed, shadowedLink{target: name, source: source})
		return nil
	case linkMissing:
		// The source may belong to a layer still being unpacked; retried once
		// every layer has finished.
		u.mu.Lock()
		u.pendingLinks = append(u.pendingLinks, pendingLink{
			source: filepath.Join(u.Root, filepath.FromSlash(source)),
			target: filepath.Join(u.Root, filepath.FromSlash(name)),
		})
		u.mu.Unlock()
		return nil
	}
	return u.installLink(tmp, name, index)
}

type linkSourceState int

const (
	linkMade     linkSourceState = iota // tmp is a link to the layer's own source
	linkShadowed                        // a higher layer owns the source path
	linkMissing                         // the source is not there (yet)
)

// linkFromOwner returns a private link to the layer's own content of source,
// for installLink to rename onto the link target.
//
// The first link to a source makes an anchor of it in the staging directory --
// under the shared lock of the source path and its ancestors, with no higher
// layer owning the path, so the content cannot change between the ownership
// check and link(2) -- and every link to that source in the layer is made from
// the anchor. They therefore share one inode even when a higher layer replaces
// the source path between two of them.
func (u *Unpacker) linkFromOwner(source string, index int32, links *layerLinks) (string, linkSourceState, error) {
	stage, err := u.stageDir()
	if err != nil {
		return "", 0, err
	}
	anchor := anchorPath(stage, index, source)
	tmp := filepath.Join(stage, fmt.Sprintf("l%d", nextTempID()))
	if _, ok := links.anchored[source]; ok {
		if err := os.Link(anchor, tmp); err != nil {
			return "", 0, err
		}
		return tmp, linkMade, nil
	}

	shadowed, releaseAncestors := u.table.holdAncestors(source, index)
	if shadowed {
		return "", linkShadowed, nil
	}
	defer releaseAncestors()
	state := u.table.state(source)
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.layer > index {
		return "", linkShadowed, nil
	}
	if err := os.MkdirAll(filepath.Dir(anchor), 0o700); err != nil {
		return "", 0, err
	}
	_ = os.Remove(anchor)
	if err := os.Link(filepath.Join(u.Root, filepath.FromSlash(source)), anchor); err != nil {
		return "", linkMissing, nil
	}
	if links.anchored == nil {
		links.anchored = map[string]struct{}{}
	}
	links.anchored[source] = struct{}{}
	if err := os.Link(anchor, tmp); err != nil {
		return "", 0, err
	}
	return tmp, linkMade, nil
}

// installLink claims target for layer index and renames the prepared link
// tmp onto it. A higher layer that owns target wins, as for any other entry.
func (u *Unpacker) installLink(tmp, target string, index int32) error {
	defer os.Remove(tmp) // gone after a successful rename; left over otherwise
	shadowed, releaseAncestors := u.table.holdAncestors(target, index)
	if shadowed {
		return nil
	}
	defer releaseAncestors()
	state := u.table.claim(target, index)
	if state == nil {
		return nil
	}
	defer u.table.release(state)
	state.isDir = false
	if err := u.ensureParent(u.Root, target); err != nil {
		return err
	}
	path := filepath.Join(u.Root, filepath.FromSlash(target))
	if err := u.install(tmp, path); err != nil {
		return err
	}
	return u.chown(path)
}

// resolveShadowedLinks makes the links whose source a higher layer took over
// while this layer was being unpacked. It reads the layer again and extracts
// just those sources, as the layer itself defined them.
func (u *Unpacker) resolveShadowedLinks(ctx context.Context, layer LayerSource, index int32, links *layerLinks, buf []byte) error {
	if len(links.shadowed) == 0 {
		return nil
	}
	stage, err := u.stageDir()
	if err != nil {
		return err
	}
	staged := make(map[string]string, len(links.shadowed)) // source -> staged copy ("" until seen)
	for _, link := range links.shadowed {
		staged[link.source] = ""
	}
	input, closeLayer, err := u.openLayerTar(ctx, layer, false)
	if err != nil {
		return err
	}
	defer closeLayer()
	reader := tar.NewReader(input)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, err := cleanEntryPath(header.Name)
		if err != nil {
			continue
		}
		if _, wanted := staged[name]; !wanted || header.Typeflag != tar.TypeReg {
			continue
		}
		copyPath := anchorPath(stage, index, name)
		if err := os.MkdirAll(filepath.Dir(copyPath), 0o700); err != nil {
			return err
		}
		if err := u.writeRegular(copyPath, header, reader, u.fileMode(header), buf); err != nil {
			return err
		}
		staged[name] = copyPath // a later entry of the same name supersedes (writeRegular replaces)
	}
	for _, link := range links.shadowed {
		copyPath := staged[link.source]
		if copyPath == "" {
			// Not a regular file of this layer: it names something from a lower
			// layer, which the final-tree retry handles.
			u.mu.Lock()
			u.pendingLinks = append(u.pendingLinks, pendingLink{
				source: filepath.Join(u.Root, filepath.FromSlash(link.source)),
				target: filepath.Join(u.Root, filepath.FromSlash(link.target)),
			})
			u.mu.Unlock()
			continue
		}
		tmp := filepath.Join(stage, fmt.Sprintf("l%d", nextTempID()))
		if err := os.Link(copyPath, tmp); err != nil {
			return fmt.Errorf("hard link %s -> %s: %w", link.target, link.source, err)
		}
		if err := u.installLink(tmp, link.target, index); err != nil {
			return err
		}
	}
	return nil
}

// stageDir returns the private directory, inside Root so that links into it
// stay on one filesystem, holding link sources and in-flight links. Unpack
// removes it before the whiteout pass.
func (u *Unpacker) stageDir() (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stagePath != "" {
		return u.stagePath, nil
	}
	dir, err := os.MkdirTemp(u.Root, ".gpw-stage-")
	if err != nil {
		return "", err
	}
	u.stagePath = dir
	return dir, nil
}

func (u *Unpacker) removeStage() {
	u.mu.Lock()
	dir := u.stagePath
	u.stagePath = ""
	u.mu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}
