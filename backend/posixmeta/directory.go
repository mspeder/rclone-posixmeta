// Wrapped fs.Directory implementation: metadata, chmod/chown.
package posixmeta

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/rclone/rclone/fs"
)

// ---------------------------------------------------------------------------
// Wrapped Directory Implementation
// ---------------------------------------------------------------------------

type posixDirectory struct {
	fs.Directory
	f *Fs
}

func (f *Fs) wrapDirectory(d fs.Directory) fs.Directory {
	if pd, ok := d.(*posixDirectory); ok {
		return pd
	}
	return &posixDirectory{Directory: d, f: f}
}

func (d *posixDirectory) Metadata(ctx context.Context) (fs.Metadata, error) {
	meta := make(fs.Metadata)
	if do, ok := d.Directory.(fs.Metadataer); ok {
		if m, err := do.Metadata(ctx); err == nil && m != nil {
			for k, v := range m {
				meta[k] = v
			}
		}
	}

	res, err := d.f.resolve(ctx, d.Remote(), true)
	if err != nil {
		return meta, err
	}

	meta["mode"] = fmt.Sprintf("0%o", res.mode)
	meta["uid"] = strconv.FormatUint(uint64(res.uid), 10)
	meta["gid"] = strconv.FormatUint(uint64(res.gid), 10)
	if res.hasBTime && !res.btime.IsZero() {
		meta["btime"] = res.btime.UTC().Format(time.RFC3339Nano)
	}
	if _, exists := meta["mtime"]; !exists {
		meta["mtime"] = d.ModTime(ctx).UTC().Format(time.RFC3339Nano)
	}
	return meta, nil
}

func (d *posixDirectory) SetMetadata(ctx context.Context, meta fs.Metadata) error {
	remote := d.Remote()
	cur, err := d.f.resolve(ctx, remote, true)
	if err != nil {
		return err
	}

	old := cur

	touched, passthrough, err := applyPOSIXAttrs(&cur, meta, false)
	if err != nil {
		return err
	}
	if touched {
		sc := d.f.buildSparseSidecar(ctx, remote, true, cur)
		if err := d.f.scheduleSidecarUpdate(ctx, remote, sc); err != nil {
			return err
		}
		// Only an ownership change (or a mode change when descendants inherit
		// it) alters what descendants resolve to, so avoid throwing the whole
		// subtree's cache away for an unrelated update.
		ownerChanged := d.f.opt.InheritParentOwner && (cur.uid != old.uid || cur.hasUID != old.hasUID || cur.gid != old.gid || cur.hasGID != old.hasGID)
		modeChanged := d.f.opt.InheritParentMode && (cur.mode != old.mode || cur.hasMode != old.hasMode)
		if ownerChanged || modeChanged {
			d.f.invalidateSubtree(remote)
			// Freezing the current children first makes a directory chmod/chown
			// set the default for entries created afterwards, like a local
			// filesystem, instead of silently rewriting what is already inside.
			d.f.pinChildAttrs(ctx, remote, old)
		}
	}

	if len(passthrough) > 0 {
		if do, ok := d.Directory.(fs.SetMetadataer); ok {
			if err := do.SetMetadata(ctx, passthrough); err != nil && !errors.Is(err, fs.ErrorNotImplemented) {
				return err
			}
		} else if mtimeStr, ok := passthrough["mtime"]; ok {
			if mt, err := time.Parse(time.RFC3339Nano, mtimeStr); err == nil {
				_ = d.f.DirSetModTime(ctx, remote, mt)
			}
		}
	}

	return nil
}

// Chmod updates the POSIX permission bits on the directory via its sparse sidecar.
func (d *posixDirectory) Chmod(ctx context.Context, mode os.FileMode) error {
	return d.SetMetadata(ctx, chmodMetadata(mode))
}

// Chown updates the POSIX uid and gid on the directory via its sparse sidecar.
func (d *posixDirectory) Chown(ctx context.Context, uid, gid int) error {
	if meta := chownMetadata(uid, gid); len(meta) > 0 {
		return d.SetMetadata(ctx, meta)
	}
	return nil
}
