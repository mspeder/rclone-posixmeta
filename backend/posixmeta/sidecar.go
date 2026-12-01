// Sidecar resolution for the sparse layout: reading a sidecar, resolving an
// entry's effective attributes, ancestor inheritance and the sparseness rules.
package posixmeta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/rclone/rclone/fs"
)

type staticDir struct {
	remote string
	when   time.Time
	fsInfo fs.Info
}

func (d *staticDir) String() string                    { return d.remote }
func (d *staticDir) Remote() string                    { return d.remote }
func (d *staticDir) ModTime(context.Context) time.Time { return d.when }
func (d *staticDir) Size() int64                       { return 0 }
func (d *staticDir) Items() int64                      { return -1 }
func (d *staticDir) ID() string                        { return "" }
func (d *staticDir) Fs() fs.Info                       { return d.fsInfo }
func (d *staticDir) SetModTime(context.Context, time.Time) error {
	return fs.ErrorNotImplemented
}

// ---------------------------------------------------------------------------
// Sidecar Resolution, Inheritance, Caching, and Coalesced Writeback
// ---------------------------------------------------------------------------

func (f *Fs) getSidecar(ctx context.Context, remote string) (*sidecarData, error) {
	return f.getSidecarAbs(ctx, f.absRemote(remote))
}

// getSidecarAbs loads the sidecar for a path relative to the wrapped remote's
// base root, caching and pending writes keyed by that absolute path.
//
// Concurrent reads of the same path are coalesced so a burst of stat calls after
// a cache miss costs one remote read chain instead of one per caller.
func (f *Fs) getSidecarAbs(ctx context.Context, absRemote string) (*sidecarData, error) {
	sc, _, err := f.getSidecarInfoAbs(ctx, absRemote)
	return sc, err
}

// getSidecarInfoAbs is getSidecarAbs plus the modification time of the sidecar
// object, which is the only mtime available for entries that have no payload
// (proxied symlinks). Pending updates report the current time because their
// object does not exist yet.
func (f *Fs) getSidecarInfoAbs(ctx context.Context, absRemote string) (*sidecarData, time.Time, error) {
	if f.dirMode {
		return f.mapEntryInfo(ctx, absRemote)
	}
	now := time.Now()

	for {
		f.mu.Lock()
		if pw, ok := f.pending[absRemote]; ok {
			cp := cloneSidecar(pw.data)
			f.mu.Unlock()
			return cp, now, nil
		}
		if ce, ok := f.cache[absRemote]; ok {
			if now.Before(ce.expiresAt) {
				cp := cloneSidecar(ce.data)
				modTime := ce.modTime
				if ce.elem != nil {
					f.cacheLRU.MoveToBack(ce.elem)
				}
				f.cacheStat.hits++
				f.mu.Unlock()
				return cp, modTime, nil
			}
			// Drop expired entries eagerly so cache_max_entries / cache_max_size
			// track live entries instead of accumulating dead keys forever.
			f.removeCacheEntryLocked(absRemote)
		}
		if ir, ok := f.reads[absRemote]; ok {
			f.mu.Unlock()
			select {
			case <-ir.done:
				return cloneSidecar(ir.sc), ir.modTime, ir.err
			case <-ctx.Done():
				return nil, time.Time{}, ctx.Err()
			}
		}
		f.cacheStat.misses++
		ir := &inflightRead{done: make(chan struct{})}
		f.reads[absRemote] = ir
		f.mu.Unlock()

		ir.sc, ir.modTime, ir.err = f.readSidecarAbs(ctx, absRemote)

		f.mu.Lock()
		delete(f.reads, absRemote)
		f.mu.Unlock()
		close(ir.done)
		return cloneSidecar(ir.sc), ir.modTime, ir.err
	}
}

// readSidecarAbs reads and parses one sidecar from the wrapped base remote and
// primes the cache with the result (including negative results).
func (f *Fs) readSidecarAbs(ctx context.Context, absRemote string) (*sidecarData, time.Time, error) {
	sc, modTime, unusable, err := readSidecarObject(ctx, f.base, f.sidecarRemote(absRemote))
	if err != nil {
		return nil, time.Time{}, err
	}
	if unusable {
		// The sparse layout fails open (the entry resolves its inherited/
		// default attributes instead of erroring), so this counter is the only
		// aggregate signal that stored metadata is being ignored. See
		// `backend cachestats`.
		f.mu.Lock()
		f.corruptSidecars++
		f.mu.Unlock()
	}
	f.putCacheAt(absRemote, sc, modTime)
	return sc, modTime, nil
}

// readSidecarObject reads and parses the sidecar at scPath from base.
//
// It returns (nil, time.Time{}, true, nil) when the sidecar is unusable
// (corrupt, truncated or written by a newer schema); those cases are logged and
// counted instead of making every stat on the entry fail, and the caller is told
// so with unusable=true (a real sidecar that is merely absent returns false).
// Otherwise it also returns the sidecar object's modification time.
func readSidecarObject(ctx context.Context, base fs.Fs, scPath string) (sc *sidecarData, modTime time.Time, unusable bool, err error) {
	scObj, err := base.NewObject(ctx, scPath)
	if err != nil {
		if errors.Is(err, fs.ErrorObjectNotFound) {
			return nil, time.Time{}, false, nil
		}
		return nil, time.Time{}, false, err
	}
	modTime = scObj.ModTime(ctx)

	rc, err := scObj.Open(ctx)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	defer func() { _ = rc.Close() }()

	// A real sidecar is well under 1 KiB; never load an arbitrarily large
	// object (which would be corrupt or hostile) into memory.
	raw, err := io.ReadAll(io.LimitReader(rc, maxSidecarSize+1))
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if int64(len(raw)) > maxSidecarSize {
		err = fmt.Errorf("sidecar %q is larger than %d bytes", scPath, maxSidecarSize)
		fs.CountError(ctx, err)
		fs.Errorf(nil, "posixmeta: %v; ignoring it", err)
		return nil, time.Time{}, true, nil
	}

	var parsed sidecarData
	if err := json.Unmarshal(raw, &parsed); err != nil {
		fs.CountError(ctx, err)
		fs.Errorf(nil, "posixmeta: corrupt sidecar JSON at %q: %v; ignoring it", scPath, err)
		return nil, time.Time{}, true, nil
	}
	if parsed.Version > sidecarSchemaVersion {
		err := fmt.Errorf("sidecar %q has schema version %d, newer than supported %d", scPath, parsed.Version, sidecarSchemaVersion)
		fs.CountError(ctx, err)
		fs.Errorf(nil, "posixmeta: %v; ignoring it", err)
		return nil, time.Time{}, true, nil
	}
	return &parsed, modTime, false, nil
}

// resolve computes the effective POSIX attributes for remote.
//
// The entry's own sidecar is read first; ancestors are only consulted for the
// attributes it does not override (mode with inherit_parent_mode, uid/gid with
// inherit_parent_owner), so a fully specified sidecar costs one lookup instead
// of one per path component.
func (f *Fs) resolve(ctx context.Context, remote string, isDir bool) (resolvedMeta, error) {
	var res resolvedMeta
	res.mode = f.defaultMode(ctx, f.absRemote(remote), isDir)
	res.uid = f.defaultUID
	res.gid = f.defaultGID

	sc, err := f.getSidecar(ctx, remote)
	if err != nil {
		return res, err
	}
	if sc != nil {
		if sc.Mode != "" {
			if parsed, err := parseOctalMode(sc.Mode, res.mode); err == nil {
				res.mode = parsed
				res.hasMode = true
			}
		}
		if sc.UID != nil {
			res.uid = *sc.UID
			res.hasUID = true
		}
		if sc.GID != nil {
			res.gid = *sc.GID
			res.hasGID = true
		}
		if sc.Symlink != "" {
			res.symlink = sc.Symlink
		}
		if sc.BTime != "" {
			// A zero-value btime (the epoch) means "unknown" and is never
			// reported, even when an older sidecar still carries it.
			if t, err := time.Parse(time.RFC3339Nano, sc.BTime); err == nil && !zeroBTime(t) {
				res.btime = t
				res.hasBTime = true
			}
		}
	}

	if f.opt.InheritParentOwner && (!res.hasUID || !res.hasGID) {
		uid, gid := f.inheritedOwner(ctx, f.absRemote(remote))
		if !res.hasUID && uid != nil {
			res.uid = *uid
			res.hasUID = true
		}
		if !res.hasGID && gid != nil {
			res.gid = *gid
			res.hasGID = true
		}
	}
	return res, nil
}

// inheritedOwner returns the uid and gid inherited from the nearest ancestor
// directory sidecars of absRemote (nearest first). Missing values are nil.
//
// Read errors on ancestors are counted and ignored: inheritance is best-effort
// and must not make every stat on the entry fail.
func (f *Fs) inheritedOwner(ctx context.Context, absRemote string) (uid, gid *uint32) {
	for _, ancestor := range ancestorDirs(absRemote) {
		sc, err := f.getSidecarAbs(ctx, ancestor)
		if err != nil {
			fs.CountError(ctx, err)
			fs.Debugf(f, "posixmeta: cannot read ancestor sidecar %q: %v", ancestor, err)
			continue
		}
		if sc == nil {
			continue
		}
		if uid == nil && sc.UID != nil {
			uid = sc.UID
		}
		if gid == nil && sc.GID != nil {
			gid = sc.GID
		}
		if uid != nil && gid != nil {
			break
		}
	}
	return uid, gid
}

// defaultMode returns the mode an entry resolves to when neither its own sidecar
// nor an explicit override applies. It is both the getattr value and the
// sparseness baseline of buildSparseSidecar, so an entry that matches it needs no
// metadata of its own.
//
// Without inherit_parent_mode this is default_file_mode / default_dir_mode. With
// it, a directory inherits the nearest ancestor directory's recorded mode
// verbatim (setuid/setgid/sticky included) and a regular file inherits that mode
// masked to 0666, i.e. without the execute and special bits: a 0755 directory
// yields 0644 files, so a default-umask create still writes no sidecar. The
// chain bottoms out at default_dir_mode (the root's own default), which makes
// default_file_mode unused in this mode.
func (f *Fs) defaultMode(ctx context.Context, absRemote string, isDir bool) os.FileMode {
	if !f.opt.InheritParentMode {
		if isDir {
			return f.defaultDirMode
		}
		return f.defaultFileMode
	}
	parent := f.inheritedDirMode(ctx, absRemote)
	if isDir {
		return parent
	}
	return parent & 0o666
}

// inheritedDirMode returns the mode of the nearest ancestor directory of
// absRemote that records one, falling back to default_dir_mode.
//
// The entry's own sidecar is never consulted: resolve applies it afterwards, and
// using it as the baseline would make buildSparseSidecar compare an override
// against itself (so a reverted sidecar could never be deleted). The walk uses
// the same base-relative ancestor set as inheritedOwner; the filesystem root
// entry itself never inherits from above it.
func (f *Fs) inheritedDirMode(ctx context.Context, absRemote string) os.FileMode {
	if absRemote == f.absRemote("") {
		// The filesystem root has no parent inside this Fs.
		return f.defaultDirMode
	}
	for _, ancestor := range ancestorDirs(absRemote) {
		if mode, ok := f.recordedMode(ctx, ancestor); ok {
			return mode
		}
	}
	if parentRemote(absRemote) == "" {
		// Directly below the base root, which is a directory too.
		if mode, ok := f.recordedMode(ctx, ""); ok {
			return mode
		}
	}
	return f.defaultDirMode
}

// recordedMode returns the mode recorded in the sidecar of absRemote, if any.
// Unreadable or unparsable ancestor sidecars are counted and skipped: mode
// inheritance is best-effort and must not make every stat fail.
func (f *Fs) recordedMode(ctx context.Context, absRemote string) (os.FileMode, bool) {
	sc, err := f.getSidecarAbs(ctx, absRemote)
	if err != nil {
		fs.CountError(ctx, err)
		fs.Debugf(f, "posixmeta: cannot read ancestor sidecar %q: %v", absRemote, err)
		return 0, false
	}
	if sc == nil || sc.Mode == "" {
		return 0, false
	}
	mode, err := parseOctalMode(sc.Mode, f.defaultDirMode)
	if err != nil {
		fs.CountError(ctx, err)
		fs.Debugf(f, "posixmeta: invalid mode in ancestor sidecar %q: %v", absRemote, err)
		return 0, false
	}
	return mode, true
}

// buildSparseSidecar returns nil if all fields match the resolved defaults
// (default_*_mode or the inherited parent mode, and default_*_id or the
// inherited ancestor owner).
func (f *Fs) buildSparseSidecar(ctx context.Context, remote string, isDir bool, desired resolvedMeta) *sidecarData {
	defaultMode := f.defaultMode(ctx, f.absRemote(remote), isDir)

	inheritedUID := f.defaultUID
	inheritedGID := f.defaultGID
	if f.opt.InheritParentOwner {
		if uid, gid := f.inheritedOwner(ctx, f.absRemote(remote)); uid != nil || gid != nil {
			if uid != nil {
				inheritedUID = *uid
			}
			if gid != nil {
				inheritedGID = *gid
			}
		}
	}

	sc := &sidecarData{
		Version: sidecarSchemaVersion,
	}
	hasAny := false

	if desired.hasMode && desired.mode != defaultMode {
		sc.Mode = fmt.Sprintf("0%o", desired.mode)
		hasAny = true
	}
	if desired.hasUID && desired.uid != inheritedUID {
		u := desired.uid
		sc.UID = &u
		hasAny = true
	}
	if desired.hasGID && desired.gid != inheritedGID {
		g := desired.gid
		sc.GID = &g
		hasAny = true
	}
	if desired.symlink != "" {
		sc.Symlink = desired.symlink
		hasAny = true
	}
	if f.opt.StoreBTime && desired.hasBTime && !zeroBTime(desired.btime) {
		sc.BTime = desired.btime.UTC().Format(time.RFC3339Nano)
		hasAny = true
	}

	if !hasAny {
		return nil
	}
	return sc
}

// pinChildAttrs freezes the direct children of dir at the attributes they
// resolved to before dir's own metadata changed, so a directory chmod/chown
// sets the default for entries created afterwards (like a local filesystem)
// instead of silently rewriting what is already inside it.
//
// old is dir's resolution captured before the update. It is exactly what the
// direct children inherited, so no ancestor walk is needed here. Only the
// attributes an entry does not record itself are pinned, and one level is
// enough: a pinned child is the new baseline for its own subtree.
//
// The same pass keeps the tree sparse after the change: when the new baseline
// lands on the values a child records itself, that sidecar no longer overrides
// anything and is deleted (invariant 1) instead of lingering as an object that
// pins nothing. A child whose sidecar still holds an override is only rewritten
// when the pin or that cleanup actually changes it.
//
// Errors are counted and logged rather than returned: the caller's own update
// already succeeded, queued sidecar writes are retried in the background, and a
// remote hiccup must not turn a successful chmod/chown into an error.
func (f *Fs) pinChildAttrs(ctx context.Context, dir string, old resolvedMeta) {
	if !f.opt.InheritParentMode && !f.opt.InheritParentOwner {
		return
	}
	entries, err := f.List(ctx, dir)
	if err != nil {
		fs.CountError(ctx, err)
		fs.Debugf(f, "posixmeta: cannot list %q to pin child metadata: %v", dir, err)
		return
	}
	for _, entry := range entries {
		child := entry.Remote()
		if isLinkRemote(child) {
			// Either a proxied symlink or a literal *.rclonelink payload: its
			// mode comes from --link-perms and the target from the payload or
			// the sidecar, so there is no mode or owner to inherit.
			continue
		}
		_, isDir := entry.(fs.Directory)
		// Resolve reports inherited values as if they were recorded, so the
		// child's own sidecar is what decides whether an attribute is inherited
		// or already pinned by the entry itself.
		own, err := f.getSidecar(ctx, child)
		if err != nil {
			fs.CountError(ctx, err)
			fs.Debugf(f, "posixmeta: cannot read sidecar of %q while pinning child metadata: %v", child, err)
			continue
		}
		cur, err := f.resolve(ctx, child, isDir)
		if err != nil {
			fs.CountError(ctx, err)
			fs.Debugf(f, "posixmeta: cannot resolve %q while pinning child metadata: %v", child, err)
			continue
		}
		if own != nil && own.Symlink != "" {
			continue
		}
		ownHasMode := own != nil && own.Mode != ""
		ownHasUID := own != nil && own.UID != nil
		ownHasGID := own != nil && own.GID != nil

		// Start from the child's own resolution so its uid/gid overrides, btime
		// or symlink target are never dropped by the wholesale sidecar write.
		desired := cur
		if f.opt.InheritParentMode && !ownHasMode {
			pinned := old.mode
			if !isDir {
				pinned &= 0o666
			}
			if pinned != cur.mode {
				desired.mode, desired.hasMode = pinned, true
			}
		}
		if f.opt.InheritParentOwner {
			if !ownHasUID && old.uid != cur.uid {
				desired.uid, desired.hasUID = old.uid, true
			}
			if !ownHasGID && old.gid != cur.gid {
				desired.gid, desired.hasGID = old.gid, true
			}
		}
		// The sparse form of desired both applies the pin and drops the fields
		// the new baseline now supplies, so a single comparison with what is
		// stored decides between rewriting, deleting and leaving it alone.
		sc := f.buildSparseSidecar(ctx, child, isDir, desired)
		if sameSidecar(sc, own) {
			continue
		}
		if err := f.scheduleSidecarUpdate(ctx, child, sc); err != nil {
			fs.CountError(ctx, err)
			fs.Debugf(f, "posixmeta: cannot pin metadata of %q: %v", child, err)
		}
	}
}
