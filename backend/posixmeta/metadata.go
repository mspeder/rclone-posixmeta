// POSIX metadata keys: parsing, splitting, applying and the small path and
// attribute helpers shared by every other file.
package posixmeta

import (
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func parseOctalMode(s string, fallback os.FileMode) (os.FileMode, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return fallback, nil
	}
	trimmed = strings.TrimPrefix(trimmed, "0o")
	trimmed = strings.TrimPrefix(trimmed, "0O")
	val, err := strconv.ParseUint(trimmed, 8, 32)
	if err != nil {
		return 0, err
	}
	// Keep the permission bits plus setuid/setgid/sticky; a larger value is a
	// file-type bit leaking in from somewhere and would corrupt getattr.
	return os.FileMode(val) & 0o7777, nil
}

// zeroBTime reports whether t means "no birth time": Go's zero time or the Unix
// epoch, which is what backends without birth-time support report (rclone's
// local backend formats statx's zero stx_btime as 1970-01-01T00:00:00Z). Such a
// value is never persisted in a sidecar.
func zeroBTime(t time.Time) bool {
	return t.IsZero() || t.Equal(time.Unix(0, 0))
}

// posixMetadataKeys is the set of metadata keys this backend stores in sidecars.
var posixMetadataKeys = map[string]struct{}{
	"mode":    {},
	"uid":     {},
	"gid":     {},
	"symlink": {},
	"btime":   {},
}

// hasPOSIXMetadata reports whether meta carries any attribute this backend owns.
func hasPOSIXMetadata(meta fs.Metadata) bool {
	for k := range meta {
		if _, ok := posixMetadataKeys[strings.ToLower(k)]; ok {
			return true
		}
	}
	return false
}

// splitPOSIXMetadata separates the attributes owned by this backend from those
// that belong to the wrapped backend.
func splitPOSIXMetadata(meta fs.Metadata) (posix, passthrough fs.Metadata) {
	posix = make(fs.Metadata)
	passthrough = make(fs.Metadata)
	for k, v := range meta {
		if _, ok := posixMetadataKeys[strings.ToLower(k)]; ok {
			posix[k] = v
		} else {
			passthrough[k] = v
		}
	}
	return posix, passthrough
}

// applyPOSIXAttrs applies the POSIX subset of meta to cur.
//
// It returns whether any POSIX attribute was set, plus the metadata entries that
// belong to the wrapped backend. allowSymlink is false for directories, whose
// symlink attribute is meaningless; atime/ctime are always dropped so reads and
// unrelated updates never cause sidecar churn.
func applyPOSIXAttrs(cur *resolvedMeta, meta fs.Metadata, allowSymlink bool) (touched bool, passthrough fs.Metadata, err error) {
	passthrough = make(fs.Metadata)
	for k, v := range meta {
		switch strings.ToLower(k) {
		case "mode":
			m, perr := parseOctalMode(v, cur.mode)
			if perr != nil {
				return false, nil, fmt.Errorf("posixmeta: invalid mode %q: %w", v, perr)
			}
			cur.mode = m
			cur.hasMode = true
			touched = true
		case "uid":
			u, perr := strconv.ParseUint(v, 10, 32)
			if perr != nil {
				return false, nil, fmt.Errorf("posixmeta: invalid uid %q: %w", v, perr)
			}
			cur.uid = uint32(u)
			cur.hasUID = true
			touched = true
		case "gid":
			g, perr := strconv.ParseUint(v, 10, 32)
			if perr != nil {
				return false, nil, fmt.Errorf("posixmeta: invalid gid %q: %w", v, perr)
			}
			cur.gid = uint32(g)
			cur.hasGID = true
			touched = true
		case "symlink":
			if !allowSymlink {
				continue
			}
			// Clearing the attribute is legal; storing a target is not unless it
			// passes the same checks as a `.rclonelink` upload (invariant 8).
			if v != "" {
				if err := validateLinkTarget(v); err != nil {
					return false, nil, err
				}
			}
			cur.symlink = v
			touched = true
		case "btime":
			if v == "" {
				cur.btime = time.Time{}
				cur.hasBTime = false
			} else {
				bt, perr := time.Parse(time.RFC3339Nano, v)
				if perr != nil {
					return false, nil, fmt.Errorf("posixmeta: invalid btime %q: %w", v, perr)
				}
				if zeroBTime(bt) {
					// The epoch means "unknown": record it as absent instead of
					// persisting a sidecar field that carries no information.
					cur.btime = time.Time{}
					cur.hasBTime = false
				} else {
					cur.btime = bt
					cur.hasBTime = true
				}
			}
			touched = true
		case "atime", "ctime":
			// Intentionally ignored to prevent read/mutation write churn.
		default:
			passthrough[k] = v
		}
	}
	return touched, passthrough, nil
}

// chmodMetadata renders a chmod request as metadata, keeping setuid/setgid/sticky.
func chmodMetadata(mode os.FileMode) fs.Metadata {
	return fs.Metadata{"mode": fmt.Sprintf("0%o", uint32(mode)&0o7777)}
}

// chownMetadata renders a chown request as metadata, omitting unchanged fields
// (the kernel passes -1 for them).
func chownMetadata(uid, gid int) fs.Metadata {
	meta := make(fs.Metadata, 2)
	if uid >= 0 {
		meta["uid"] = strconv.Itoa(uid)
	}
	if gid >= 0 {
		meta["gid"] = strconv.Itoa(gid)
	}
	return meta
}

// parentRemote returns the parent of a wrapper-relative path ("" for top-level).
func parentRemote(remote string) string {
	clean := strings.Trim(remote, "/")
	parent := path.Dir(clean)
	if parent == "." || parent == "/" {
		return ""
	}
	return parent
}

// ancestorDirs returns parent directory paths ordered nearest-first (e.g., "a/b/c" -> ["a/b", "a"]).
func ancestorDirs(remote string) []string {
	clean := strings.Trim(remote, "/")
	if clean == "" || !strings.Contains(clean, "/") {
		return nil
	}
	var out []string
	cur := path.Dir(clean)
	for cur != "." && cur != "/" && cur != "" {
		out = append(out, cur)
		next := path.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return out
}

// sameSidecar reports whether a and b hold the same overrides, so callers can
// skip a write that would change nothing. The schema version records the
// document layout rather than an attribute and is ignored here.
func sameSidecar(a, b *sidecarData) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Mode != b.Mode || a.Symlink != b.Symlink || a.BTime != b.BTime {
		return false
	}
	return sameUint32Ptr(a.UID, b.UID) && sameUint32Ptr(a.GID, b.GID)
}

// sameUint32Ptr compares two optional sidecar values.
func sameUint32Ptr(a, b *uint32) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cloneSidecar(sc *sidecarData) *sidecarData {
	if sc == nil {
		return nil
	}
	cp := *sc
	if sc.UID != nil {
		u := *sc.UID
		cp.UID = &u
	}
	if sc.GID != nil {
		g := *sc.GID
		cp.GID = &g
	}
	return &cp
}
