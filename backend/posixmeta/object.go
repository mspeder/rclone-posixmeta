// Wrapped fs.Object implementation: metadata, chmod/chown and removal.
package posixmeta

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// ---------------------------------------------------------------------------
// Wrapped Object Implementation
// ---------------------------------------------------------------------------

type posixObject struct {
	fs.Object
	f *Fs
}

func (f *Fs) wrapObject(o fs.Object) fs.Object {
	if po, ok := o.(*posixObject); ok {
		return po
	}
	return &posixObject{Object: o, f: f}
}

func unwrapObject(o fs.Object) fs.Object {
	if po, ok := o.(*posixObject); ok {
		return po.Object
	}
	return o
}

func (o *posixObject) Fs() fs.Info { return o.f }

func (o *posixObject) UnWrap() fs.Object { return o.Object }

func (o *posixObject) SetModTime(ctx context.Context, t time.Time) error {
	return o.Object.SetModTime(ctx, t)
}

func (o *posixObject) Hash(ctx context.Context, ht hash.Type) (string, error) {
	return o.Object.Hash(ctx, ht)
}

func (o *posixObject) MimeType(ctx context.Context) string {
	if do, ok := o.Object.(interface {
		MimeType(context.Context) string
	}); ok {
		return do.MimeType(ctx)
	}
	return fs.MimeType(ctx, o.Object)
}

func (o *posixObject) Remove(ctx context.Context) error {
	remote := o.Remote()
	if err := o.Object.Remove(ctx); err != nil {
		return err
	}
	// Drop any debounced update and wait out an in-flight write first: a late
	// writeback would otherwise recreate the sidecar of a deleted object.
	o.f.quiesceAbs(ctx, o.f.absRemote(remote))
	if err := o.f.deleteSidecarImmediate(ctx, remote); err != nil {
		fs.Debugf(o.f, "posixmeta: cannot remove sidecar for %q: %v", remote, err)
	}
	return nil
}

// Chmod updates the POSIX permission bits on the object via its sparse sidecar.
func (o *posixObject) Chmod(ctx context.Context, mode os.FileMode) error {
	return o.SetMetadata(ctx, chmodMetadata(mode))
}

// Chown updates the POSIX uid and gid on the object via its sparse sidecar.
func (o *posixObject) Chown(ctx context.Context, uid, gid int) error {
	if meta := chownMetadata(uid, gid); len(meta) > 0 {
		return o.SetMetadata(ctx, meta)
	}
	return nil
}

// Metadata merges underlying object metadata with resolved POSIX sidecar attributes.
func (o *posixObject) Metadata(ctx context.Context) (fs.Metadata, error) {
	meta := make(fs.Metadata)
	if do, ok := o.Object.(fs.Metadataer); ok {
		if m, err := do.Metadata(ctx); err == nil && m != nil {
			for k, v := range m {
				meta[k] = v
			}
		}
	}

	res, err := o.f.resolve(ctx, o.Remote(), false)
	if err != nil {
		return meta, err
	}

	meta["mode"] = fmt.Sprintf("0%o", res.mode)
	meta["uid"] = strconv.FormatUint(uint64(res.uid), 10)
	meta["gid"] = strconv.FormatUint(uint64(res.gid), 10)
	if res.symlink != "" {
		meta["symlink"] = res.symlink
	}
	if res.hasBTime && !res.btime.IsZero() {
		meta["btime"] = res.btime.UTC().Format(time.RFC3339Nano)
	}
	if _, exists := meta["mtime"]; !exists {
		meta["mtime"] = o.ModTime(ctx).UTC().Format(time.RFC3339Nano)
	}
	return meta, nil
}

// SetMetadata updates POSIX attributes (mode, uid, gid, symlink, btime) in the sparse sidecar
// and forwards any remaining metadata/mtime changes to the wrapped object.
func (o *posixObject) SetMetadata(ctx context.Context, meta fs.Metadata) error {
	remote := o.Remote()
	cur, err := o.f.resolve(ctx, remote, false)
	if err != nil {
		return err
	}

	touched, passthrough, err := applyPOSIXAttrs(&cur, meta, true)
	if err != nil {
		return err
	}
	if touched {
		sc := o.f.buildSparseSidecar(ctx, remote, false, cur)
		if err := o.f.scheduleSidecarUpdate(ctx, remote, sc); err != nil {
			return err
		}
	}

	if len(passthrough) > 0 {
		if do, ok := o.Object.(fs.SetMetadataer); ok {
			if err := do.SetMetadata(ctx, passthrough); err != nil && !errors.Is(err, fs.ErrorNotImplemented) {
				return err
			}
		} else if mtimeStr, ok := passthrough["mtime"]; ok {
			if mt, err := time.Parse(time.RFC3339Nano, mtimeStr); err == nil {
				_ = o.Object.SetModTime(ctx, mt)
			}
		}
	}

	return nil
}
