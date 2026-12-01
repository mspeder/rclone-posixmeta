// Package posixmeta implements an rclone wrapper backend that persists live POSIX
// metadata (mode, uid, gid, symlink target, and btime) in sparse per-entry
// sidecar files while delegating file payloads and mtime to a wrapped remote.
package posixmeta

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/atexit"
)

const (
	sidecarSchemaVersion = 1
	defaultSidecarPrefix = ".posixmeta"

	// maxLinkTargetSize bounds the target read when a symlink is proxied into
	// its sidecar. A real target is far below PATH_MAX, so anything larger is
	// rejected instead of being stored.
	maxLinkTargetSize = 64 << 10

	// overwriteMetadataPreserve keeps an existing sidecar when an object is
	// overwritten without POSIX metadata (the safe default for VFS writeback).
	overwriteMetadataPreserve = "preserve"
	// overwriteMetadataReset drops the sidecar unless the upload carries POSIX
	// metadata, so stale mode/owner never leaks onto new content.
	overwriteMetadataReset = "reset"
)

func init() {
	fs.Register(&fs.RegInfo{
		Name:        "posixmeta",
		Description: "POSIX metadata sidecar wrapper remote",
		CommandHelp: []fs.CommandHelp{
			{
				Name:  "setmeta",
				Short: "Set POSIX metadata on an object or directory",
				Long:  "Updates POSIX metadata attributes (mode, uid, gid, symlink, btime) for a target path and flushes the sidecar.",
			},
			{
				Name:  "cachestats",
				Short: "Show sidecar cache occupancy and effectiveness",
				Long:  "Reports cached entry count, approximate memory usage, configured caps, hit/miss/eviction counters and the pending writeback count.",
			},
			{
				Name:  "repair",
				Short: "Check and repair directory metadata maps",
				Long:  "Validates every directory map of a sidecar_layout=dir remote, optionally quarantining and salvaging corrupt maps, dropping invalid entries and orphan keys, and removing stale staging objects. Dry run unless -o dry_run=false -o confirm=REPAIR is given.",
			},
		},
		NewFs: NewFs,
		MetadataInfo: &fs.MetadataInfo{
			System: map[string]fs.MetadataHelp{
				"mode": {
					Help:     "POSIX file mode and permission bits (octal, e.g. 0644 or 0755)",
					Type:     "octal",
					Example:  "0755",
					ReadOnly: false,
				},
				"uid": {
					Help:     "POSIX user ID (owner)",
					Type:     "decimal",
					Example:  "1000",
					ReadOnly: false,
				},
				"gid": {
					Help:     "POSIX group ID",
					Type:     "decimal",
					Example:  "1000",
					ReadOnly: false,
				},
				"btime": {
					Help:     "Birth / creation timestamp (RFC3339Nano)",
					Type:     "RFC 3339",
					Example:  "2026-11-22T08:00:00Z",
					ReadOnly: false,
				},
			},
			Help: "Stores sparse POSIX metadata (mode, uid, gid, symlink, btime) in per-entry sidecars.",
		},
		Options: []fs.Option{
			{
				Name:     "remote",
				Help:     "Remote to wrap (e.g., pcloud_crypt: or pcloud:folder).",
				Required: true,
			},
			{
				Name:    "default_file_mode",
				Help:    "Default POSIX mode for regular files when no sidecar override exists (octal). Unused when inherit_parent_mode is enabled, which derives the file mode from its parent directory instead.",
				Default: "0644",
			},
			{
				Name:    "default_dir_mode",
				Help:    "Default POSIX mode for directories when no sidecar override exists (octal).",
				Default: "0755",
			},
			{
				Name:    "default_uid",
				Help:    "Default UID when no sidecar or inherited parent UID applies (-1 uses current process UID).",
				Default: -1,
			},
			{
				Name:    "default_gid",
				Help:    "Default GID when no sidecar or inherited parent GID applies (-1 uses current process GID).",
				Default: -1,
			},
			{
				Name:    "inherit_parent_owner",
				Help:    "Inherit uid/gid from the nearest ancestor directory with an explicit override before falling back to defaults. A directory chown freezes its existing direct children at their current owner and drops an override that becomes equal to the inherited one, so the new owner applies to entries created afterwards (retarget an existing tree with chown -R).",
				Default: true,
			},
			{
				Name:    "inherit_parent_mode",
				Help:    "Derive an entry's default mode from its parent directory instead of default_file_mode/default_dir_mode: directories inherit the nearest ancestor directory's recorded mode exactly (setuid/setgid/sticky included), regular files inherit that mode with the execute and special bits removed (mode & 0666), and the remote's root falls back to default_dir_mode. Entries whose mode equals the inherited value stay sparse. A directory chmod freezes its existing direct children at their current mode and drops an override that becomes equal to the inherited one, so the new mode applies to entries created afterwards (retarget an existing tree with chmod -R). default_file_mode is unused while this is enabled.",
				Default: false,
			},
			{
				Name:    "store_btime",
				Help:    "Persist btime in sidecars. When false, btime is accepted but never written and a stored btime is dropped by the next metadata update. A zero birth time (the Unix epoch, as reported for filesystems without btime support) is never stored, even when this is true.",
				Default: true,
			},
			{
				Name:    "sidecar_prefix",
				Help:    "Prefix used to name sidecars in the same directory as their entry: `<prefix>.<name>`. The base root entry, which has no name, uses the bare prefix.",
				Default: defaultSidecarPrefix,
			},
			{
				Name:    "sidecar_layout",
				Help:    "On-disk metadata layout: 'sparse' stores one `<prefix>.<name>` sidecar per entry that has overrides, 'dir' stores one `<prefix>` map per directory holding all of its entries. The layout is recorded in the remote's root map and must match, since the two are never converted automatically.",
				Default: layoutSparse,
				Examples: []fs.OptionExample{
					{Value: layoutSparse, Help: "One sidecar per entry with overrides (schema v1)."},
					{Value: layoutDir, Help: "One aggregate metadata map per directory (schema v2)."},
				},
			},
			{
				Name:    "on_corrupt",
				Help:    "How to treat an unreadable directory map: 'error' fails reads and mutations for that directory (fail closed), 'warn' logs it and serves default attributes while still refusing to overwrite it.",
				Default: onCorruptError,
				Examples: []fs.OptionExample{
					{Value: onCorruptError, Help: "Fail reads and mutations for the affected directory."},
					{Value: onCorruptWarn, Help: "Log and use default attributes, never overwriting the map."},
				},
			},
			{
				Name:    "map_max_entries",
				Help:    "Maximum number of entries accepted in one directory map (sidecar_layout=dir; 0 = unlimited). A larger map is treated as corrupt.",
				Default: defaultMapMaxEntries,
			},
			{
				Name:    "map_max_bytes",
				Help:    "Maximum accepted size of one directory map (sidecar_layout=dir; 0 = unlimited). A larger map is treated as corrupt.",
				Default: fs.SizeSuffix(defaultMapMaxBytes),
			},
			{
				Name:    "hide_sidecars",
				Help:    "Hide sidecar files from directory listings.",
				Default: true,
			},
			{
				Name:    "proxy_links",
				Help:    "Store `<name>.rclonelink` symlinks in the `symlink` attribute of the entry's single sidecar instead of uploading a payload object, and emulate the `.rclonelink` entry from that sidecar (use together with --vfs-links).",
				Default: false,
			},
			{
				Name:    "cache_ttl",
				Help:    "In-memory TTL for cached sidecar metadata entries.",
				Default: fs.Duration(5 * time.Minute),
			},
			{
				Name:    "cache_max_entries",
				Help:    "Maximum number of cached sidecar entries, evicting least recently used first (0 = unlimited).",
				Default: 65536,
			},
			{
				Name:    "cache_max_size",
				Help:    "Approximate maximum memory used by the sidecar cache, evicting least recently used first (0 = unlimited).",
				Default: fs.SizeSuffix(64 << 20),
			},
			{
				Name:    "writeback_delay",
				Help:    "Debounce delay before flushing coalesced sidecar metadata changes to the wrapped remote.",
				Default: fs.Duration(500 * time.Millisecond),
			},
			{
				Name:    "writeback_workers",
				Help:    "Number of concurrent sidecar writeback workers (0 persists synchronously in the calling goroutine).",
				Default: 4,
			},
			{
				Name:    "writeback_retry_max",
				Help:    "Maximum backoff between retries of a failed sidecar write; updates are retried for the lifetime of the process.",
				Default: fs.Duration(5 * time.Minute),
			},
			{
				Name:    "pending_max_entries",
				Help:    "Maximum number of debounced sidecar updates kept in memory; beyond this updates are persisted synchronously so nothing is lost (0 = unlimited).",
				Default: 65536,
			},
			{
				Name:    "prefetch_workers",
				Help:    "Number of concurrent sidecar prefetches issued while listing a directory (0 disables prefetching; sidecar absence is always cached for free).",
				Default: 8,
			},
			{
				Name:    "overwrite_metadata",
				Help:    "How to treat existing sidecar metadata when an object is overwritten: 'preserve' keeps the mode/uid/gid of the previous object (safe for VFS writeback), 'reset' drops it unless the upload carries POSIX metadata.",
				Default: overwriteMetadataPreserve,
				Examples: []fs.OptionExample{
					{Value: overwriteMetadataPreserve, Help: "Keep the previous object's metadata across overwrites."},
					{Value: overwriteMetadataReset, Help: "Drop stale metadata unless the upload carries its own."},
				},
			},
		},
	})
}

// Options defines the configuration fields for the posixmeta backend.
type Options struct {
	Remote             string        `config:"remote"`
	DefaultFileMode    string        `config:"default_file_mode"`
	DefaultDirMode     string        `config:"default_dir_mode"`
	DefaultUID         int           `config:"default_uid"`
	DefaultGID         int           `config:"default_gid"`
	InheritParentOwner bool          `config:"inherit_parent_owner"`
	InheritParentMode  bool          `config:"inherit_parent_mode"`
	StoreBTime         bool          `config:"store_btime"`
	SidecarPrefix      string        `config:"sidecar_prefix"`
	SidecarLayout      string        `config:"sidecar_layout"`
	OnCorrupt          string        `config:"on_corrupt"`
	MapMaxEntries      int           `config:"map_max_entries"`
	MapMaxBytes        fs.SizeSuffix `config:"map_max_bytes"`
	HideSidecars       bool          `config:"hide_sidecars"`
	ProxyLinks         bool          `config:"proxy_links"`
	CacheTTL           fs.Duration   `config:"cache_ttl"`
	CacheMaxEntries    int           `config:"cache_max_entries"`
	CacheMaxSize       fs.SizeSuffix `config:"cache_max_size"`
	WritebackDelay     fs.Duration   `config:"writeback_delay"`
	WritebackWorkers   int           `config:"writeback_workers"`
	WritebackRetryMax  fs.Duration   `config:"writeback_retry_max"`
	PendingMaxEntries  int           `config:"pending_max_entries"`
	PrefetchWorkers    int           `config:"prefetch_workers"`
	OverwriteMetadata  string        `config:"overwrite_metadata"`
}

// maxSidecarSize bounds how much of a sidecar object is read. A real sidecar is
// well under 1 KiB, so anything larger is treated as corrupt instead of being
// loaded into memory.
const maxSidecarSize = 1 << 20

// writebackTimeout bounds a single sidecar writeback attempt.
const writebackTimeout = 60 * time.Second

// sidecarData represents the sparse JSON payload stored in the entry's
// `<dir>/.posixmeta.<entry>` sidecar.
// Only fields differing from resolved defaults/inherited values are serialized.
type sidecarData struct {
	Version int     `json:"v"`
	Mode    string  `json:"mode,omitempty"`
	UID     *uint32 `json:"uid,omitempty"`
	GID     *uint32 `json:"gid,omitempty"`
	Symlink string  `json:"symlink,omitempty"`
	BTime   string  `json:"btime,omitempty"`
}

// resolvedMeta holds effective POSIX attributes for an entry.
type resolvedMeta struct {
	mode     os.FileMode
	hasMode  bool
	uid      uint32
	hasUID   bool
	gid      uint32
	hasGID   bool
	symlink  string
	btime    time.Time
	hasBTime bool
}

// cacheEntry is one cached sidecar resolution. Entries are kept in LRU order by
// Fs.cacheLRU so the cache can be bounded without periodic scans.
type cacheEntry struct {
	data      *sidecarData // nil means confirmed absent on wrapped remote
	modTime   time.Time    // modification time of the sidecar object itself
	expiresAt time.Time
	size      int64         // approximate memory cost used for cache_max_size
	elem      *list.Element // list item value is the absRemote cache key
}

// cacheStats counts cache effectiveness for the `cachestats` backend command.
type cacheStats struct {
	hits      uint64
	misses    uint64
	evictions uint64
}

// cacheEntryOverhead approximates the fixed per-entry cost (struct, map bucket,
// list element and string headers) that cache_max_size must account for.
const cacheEntryOverhead = 96

// pendingWrite is one debounced sidecar update. The timer only enqueues the
// path for the worker pool; the entry itself is the source of truth and is kept
// until a write succeeds, so transient remote failures are retried instead of
// silently dropped.
type pendingWrite struct {
	data  *sidecarData // nil means delete sidecar
	gen   uint64
	due   time.Time
	fails int
	timer *time.Timer
}

// inflightRead deduplicates concurrent sidecar reads of the same path.
type inflightRead struct {
	done    chan struct{}
	sc      *sidecarData
	modTime time.Time
	err     error
}

// writebackStats counts sidecar writeback activity for the cachestats command.
type writebackStats struct {
	written  uint64
	failed   uint64
	retried  uint64
	overflow uint64 // debounced updates persisted synchronously because pending was full
	lastErr  error
}

// Fs wraps an underlying fs.Fs and overlays sparse POSIX metadata sidecars.
type Fs struct {
	name            string
	root            string
	wrapped         fs.Fs
	base            fs.Fs // wrapped remote opened at its base root for sidecar access
	opt             Options
	features        *fs.Features
	defaultFileMode os.FileMode
	defaultDirMode  os.FileMode
	defaultUID      uint32
	defaultGID      uint32

	mu         sync.Mutex
	cache      map[string]*cacheEntry
	cacheLRU   *list.List // least recently used at the front
	cacheBytes int64      // sum of cacheEntry.size over cache
	cacheStat  cacheStats
	reads      map[string]*inflightRead
	// corruptSidecars counts sparse sidecars that could not be used (corrupt,
	// oversized or future schema). The sparse layout fails open, so this is the
	// only aggregate signal that stored metadata is being ignored.
	corruptSidecars uint64

	// dir layout: cache and writeback state of the per-directory maps
	dirMode        bool
	maps           map[string]*mapState
	mapsLRU        *list.List // least recently used at the front
	mapBytes       int64
	mapLoads       map[string]*mapLoad
	rootMapEnsured bool
	stageID        string        // random per-Fs identifier for staging object names
	stageSeq       atomic.Uint64 // unique suffix for staging objects of map writes

	pending   map[string]*pendingWrite // absRemote -> latest debounced update
	inflight  map[string]uint64        // absRemote -> generation being persisted
	writeGen  uint64                   // global update sequence
	writeStat writebackStats
	ready     chan string // scheduler -> worker handoff
	stopCh    chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
	stopped   bool
	workers   sync.WaitGroup
	notify    chan struct{} // closed and replaced whenever a writeback finishes

	// Background sidecar prefetch of List. It never delays a listing, so it is
	// bounded in batches in flight and cancelled by Shutdown.
	prefetchCtx    context.Context
	cancelPrefetch context.CancelFunc
	prefetchSlots  chan struct{}
	prefetchBG     sync.WaitGroup
}

// NewFs constructs a new posixmeta wrapper filesystem.
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	err := configstruct.Set(m, opt)
	if err != nil {
		return nil, err
	}
	if opt.Remote == "" {
		return nil, errors.New("posixmeta: 'remote' option is required")
	}
	if opt.SidecarPrefix == "" {
		opt.SidecarPrefix = defaultSidecarPrefix
	}
	if err := validateSidecarPrefix(opt.SidecarPrefix); err != nil {
		return nil, err
	}
	if legacySuffix, ok := m.Get("sidecar_suffix"); ok && legacySuffix != "" {
		fs.Logf(nil, "posixmeta: the sidecar_suffix option was removed; sidecars are now '<prefix>.<name>' (sidecar_prefix=%q) and existing '<name>.posixmeta' files are no longer recognised", opt.SidecarPrefix)
	}
	switch opt.OverwriteMetadata {
	case "":
		opt.OverwriteMetadata = overwriteMetadataPreserve
	case overwriteMetadataPreserve, overwriteMetadataReset:
	default:
		return nil, fmt.Errorf("posixmeta: invalid overwrite_metadata %q (want %q or %q)", opt.OverwriteMetadata, overwriteMetadataPreserve, overwriteMetadataReset)
	}
	switch opt.SidecarLayout {
	case "":
		opt.SidecarLayout = layoutSparse
	case layoutSparse, layoutDir:
	default:
		return nil, fmt.Errorf("posixmeta: invalid sidecar_layout %q (want %q or %q)", opt.SidecarLayout, layoutSparse, layoutDir)
	}
	switch opt.OnCorrupt {
	case "":
		opt.OnCorrupt = onCorruptError
	case onCorruptError, onCorruptWarn:
	default:
		return nil, fmt.Errorf("posixmeta: invalid on_corrupt %q (want %q or %q)", opt.OnCorrupt, onCorruptError, onCorruptWarn)
	}
	if opt.MapMaxEntries <= 0 {
		opt.MapMaxEntries = defaultMapMaxEntries
	}
	if opt.MapMaxBytes <= 0 {
		opt.MapMaxBytes = defaultMapMaxBytes
	}
	if opt.SidecarLayout != layoutDir {
		if _, ok := m.Get("map_max_entries"); ok {
			fs.Debugf(nil, "posixmeta: map_max_entries/map_max_bytes only apply to sidecar_layout=dir")
		}
	}

	fileMode, err := parseOctalMode(opt.DefaultFileMode, 0o644)
	if err != nil {
		return nil, fmt.Errorf("posixmeta: invalid default_file_mode %q: %w", opt.DefaultFileMode, err)
	}
	dirMode, err := parseOctalMode(opt.DefaultDirMode, 0o755)
	if err != nil {
		return nil, fmt.Errorf("posixmeta: invalid default_dir_mode %q: %w", opt.DefaultDirMode, err)
	}

	defUID := uint32(os.Getuid())
	if opt.DefaultUID >= 0 {
		defUID = uint32(opt.DefaultUID)
	}
	defGID := uint32(os.Getgid())
	if opt.DefaultGID >= 0 {
		defGID = uint32(opt.DefaultGID)
	}

	wrappedRoot := opt.Remote
	if root != "" {
		if strings.HasSuffix(wrappedRoot, ":") || strings.HasSuffix(wrappedRoot, "/") {
			wrappedRoot += root
		} else {
			wrappedRoot += "/" + root
		}
	}

	wrappedFs, err := fs.NewFs(ctx, wrappedRoot)
	// A proxied symlink has no payload, so opening its exact path normally
	// fails with ErrorObjectNotFound; the probe below decides whether it is a
	// link instead.
	probeLinkRoot := err == nil || errors.Is(err, fs.ErrorObjectNotFound)
	if err != nil && !errors.Is(err, fs.ErrorIsFile) && !probeLinkRoot {
		return nil, fmt.Errorf("posixmeta: failed to open wrapped remote %q: %w", wrappedRoot, err)
	}

	// Backends that support file roots (e.g. local) return ErrorIsFile and
	// re-root themselves at the file's parent directory. Mirror that so rclone
	// commands such as `moveto pm:file pm:file2` operate on the parent
	// directory with the file name as the source remote.
	actualRoot := root
	if errors.Is(err, fs.ErrorIsFile) {
		actualRoot = parentRemote(root)
	}

	// Mirror the same file-root behaviour for proxied symlinks: they have no
	// payload object, so the wrapped backend cannot report fs.ErrorIsFile for
	// them. Probe the sidecar and re-root the wrapped remote at the parent.
	linkFile := false
	if !errors.Is(err, fs.ErrorIsFile) && probeLinkRoot && opt.ProxyLinks && root != "" && isLinkRemote(root) {
		probeFs, probeErr := fs.NewFs(ctx, opt.Remote)
		if probeErr != nil {
			return nil, fmt.Errorf("posixmeta: failed to open sidecar base remote %q: %w", opt.Remote, probeErr)
		}
		probeTarget := strings.TrimSuffix(root, fs.LinkSuffix)
		var sc *sidecarData
		var scErr error
		if opt.SidecarLayout == layoutDir {
			sc, _, scErr = readMapEntryRaw(ctx, probeFs, opt.SidecarPrefix, probeTarget)
		} else {
			sc, _, _, scErr = readSidecarObject(ctx, probeFs, sidecarPathFor(opt.SidecarPrefix, probeTarget))
		}
		if scErr == nil && sc != nil && sc.Symlink != "" {
			parent := parentRemote(root)
			parentRoot := opt.Remote
			if parent != "" {
				parentRoot = joinRootRemote(opt.Remote, parent)
			}
			wrappedFs, err = fs.NewFs(ctx, parentRoot)
			if err != nil && !errors.Is(err, fs.ErrorIsFile) {
				return nil, fmt.Errorf("posixmeta: failed to open wrapped remote %q: %w", parentRoot, err)
			}
			actualRoot = parent
			linkFile = true
		}
	}
	if !linkFile && !errors.Is(err, fs.ErrorIsFile) && err != nil {
		return nil, fmt.Errorf("posixmeta: failed to open wrapped remote %q: %w", wrappedRoot, err)
	}

	f := &Fs{
		name:            name,
		root:            actualRoot,
		wrapped:         wrappedFs,
		base:            wrappedFs,
		opt:             *opt,
		defaultFileMode: fileMode,
		defaultDirMode:  dirMode,
		defaultUID:      defUID,
		defaultGID:      defGID,
		cache:           make(map[string]*cacheEntry),
		cacheLRU:        list.New(),
		reads:           make(map[string]*inflightRead),
		pending:         make(map[string]*pendingWrite),
		inflight:        make(map[string]uint64),
		ready:           make(chan string, max(4, 4*opt.WritebackWorkers)),
		stopCh:          make(chan struct{}),
		notify:          make(chan struct{}),
		dirMode:         opt.SidecarLayout == layoutDir,
		maps:            make(map[string]*mapState),
		mapsLRU:         list.New(),
		mapLoads:        make(map[string]*mapLoad),
		stageID:         uniqueStageID(),
		prefetchSlots:   make(chan struct{}, maxPrefetchBatches),
	}
	// Derive the prefetch context from a background context: it must outlive the
	// List call that queued the work and is stopped by Shutdown.
	f.prefetchCtx, f.cancelPrefetch = context.WithCancel(context.Background())

	// When rooted at a subdirectory, sidecars for the root entry itself and for
	// its ancestors live outside the wrapped root. Open the wrapped remote at
	// its base so those sidecars can still be read, written, moved and removed.
	if actualRoot != "" && opt.Remote != wrappedRoot {
		baseFs, baseErr := fs.NewFs(ctx, opt.Remote)
		if baseErr != nil {
			return nil, fmt.Errorf("posixmeta: failed to open sidecar base remote %q: %w", opt.Remote, baseErr)
		}
		f.base = baseFs
	}

	// Refuse to operate on a remote written by the other layout: their metadata
	// is not interoperable and silently ignoring it would show wrong ownership.
	if layoutErr := f.detectLayout(ctx); layoutErr != nil {
		return nil, layoutErr
	}

	f.features = (&fs.Features{
		CaseInsensitive:          wrappedFs.Features().CaseInsensitive,
		DuplicateFiles:           wrappedFs.Features().DuplicateFiles,
		ReadMimeType:             wrappedFs.Features().ReadMimeType,
		WriteMimeType:            wrappedFs.Features().WriteMimeType,
		CanHaveEmptyDirectories:  wrappedFs.Features().CanHaveEmptyDirectories,
		BucketBased:              wrappedFs.Features().BucketBased,
		BucketBasedRootOK:        wrappedFs.Features().BucketBasedRootOK,
		SetTier:                  wrappedFs.Features().SetTier,
		GetTier:                  wrappedFs.Features().GetTier,
		ReadMetadata:             true,
		WriteMetadata:            true,
		UserMetadata:             true,
		ReadDirMetadata:          true,
		WriteDirMetadata:         true,
		UserDirMetadata:          true,
		SlowModTime:              wrappedFs.Features().SlowModTime,
		NoMultiThreading:         wrappedFs.Features().NoMultiThreading,
		DirModTimeUpdatesOnWrite: wrappedFs.Features().DirModTimeUpdatesOnWrite,
	}).Fill(ctx, f)

	// Disable ServerSideAcrossConfigs unless wrapped supports it cleanly with sidecar awareness.
	f.features.ServerSideAcrossConfigs = false

	// Only advertise optional capabilities that the wrapped backend actually
	// has, so callers fall back to their generic implementations instead of
	// discovering at call time that we cannot help.
	wrappedFeatures := wrappedFs.Features()
	if wrappedFeatures.Copy == nil {
		f.features.Copy = nil
	}
	if wrappedFeatures.ChangeNotify == nil {
		f.features.ChangeNotify = nil
	}
	if wrappedFeatures.About == nil {
		f.features.About = nil
	}

	// Misconfiguration that silently degrades metadata ownership or unbounded
	// memory use is worth telling the operator about up front.
	if opt.CacheTTL <= 0 {
		fs.Debugf(f, "cache_ttl is <= 0: sidecar metadata will not be cached, so every stat costs a remote round-trip per entry and ancestor")
	}
	if opt.CacheMaxEntries <= 0 || opt.CacheMaxSize <= 0 {
		fs.Logf(f, "cache_max_entries=%d cache_max_size=%d: the sidecar cache is unbounded", opt.CacheMaxEntries, int64(opt.CacheMaxSize))
	}
	if opt.WritebackWorkers <= 0 {
		fs.Debugf(f, "writeback_workers=0: sidecar updates are persisted synchronously")
	}

	f.registerExitFlush()

	if linkFile {
		return f, fs.ErrorIsFile
	}
	return f, err
}

// Name returns the configured remote name.
func (f *Fs) Name() string { return f.name }

// Root returns the root path within the remote.
func (f *Fs) Root() string { return f.root }

// String returns a human-readable description of the remote.
func (f *Fs) String() string {
	return fmt.Sprintf("posixmeta(%s)", f.wrapped.String())
}

// Precision returns the timestamp precision of the wrapped filesystem.
func (f *Fs) Precision() time.Duration { return f.wrapped.Precision() }

// Hashes returns the supported hash types of the wrapped filesystem.
func (f *Fs) Hashes() hash.Set { return f.wrapped.Hashes() }

// Features returns the optional features supported by this wrapper.
func (f *Fs) Features() *fs.Features { return f.features }

// RequiresMetadataPush reports that mounting this backend without
// --metadata-push would silently hide the stored mode/uid/gid and drop
// chmod/chown requests, so the mount command rejects that combination.
// The flag is irrelevant for non-mount uses (copy, lsjson, setmeta, ...).
func (f *Fs) RequiresMetadataPush() bool { return true }

// UnWrap returns the underlying wrapped fs.Fs.
func (f *Fs) UnWrap() fs.Fs { return f.wrapped }

// WrapFs returns the filesystem wrapping this one, if any.
func (f *Fs) WrapFs() fs.Fs { return nil }

// SetWrapper satisfies fs.Wrapper if embedded in another wrapper.
func (f *Fs) SetWrapper(wrapper fs.Fs) {}

// absRemote maps a remote relative to this Fs root to a path relative to the
// wrapped remote's base root (the value of the `remote` option).
func (f *Fs) absRemote(remote string) string {
	return joinRootRemote(f.root, remote)
}

// joinRootRemote joins a wrapper root and a wrapper-relative remote, treating
// "" as the base root.
func joinRootRemote(root, remote string) string {
	root = strings.Trim(root, "/")
	remote = strings.Trim(remote, "/")
	switch {
	case root == "":
		return remote
	case remote == "":
		return root
	default:
		return root + "/" + remote
	}
}

// sidecarPathFor returns the sidecar path for a remote relative to the wrapped
// base root. Sidecars live in the same directory as their entry and carry the
// entry name after the prefix, e.g. "dir/name" -> "dir/.posixmeta.name".
//
// The base root entry ("") is the one exception: it is a directory with no name
// inside its own tree, so its sidecar is the bare prefix stored *inside* that
// directory ("<base>/.posixmeta"). Its parent is outside the configured remote
// (for pcloud/crypt roots it may be the account root), so writing
// "<parent>/.posixmeta.<name>" there would escape the configured remote and a
// `purge` of the root could not clean it up. Any other root keeps the normal
// form: an Fs rooted at "dir" stores dir's attributes in "<base>/.posixmeta.dir".
// The bare prefix stays unambiguous because sidecarTarget only maps
// "<prefix>.<name>" back to an entry, so listings never synthesise a visible
// entry for it.
func sidecarPathFor(prefix, absRemote string) string {
	clean := strings.Trim(strings.TrimSuffix(absRemote, "/"), "/")
	if clean == "" {
		return prefix
	}
	dir, base := path.Split(clean)
	return dir + prefix + "." + base
}

func (f *Fs) sidecarRemote(remote string) string {
	return sidecarPathFor(f.opt.SidecarPrefix, remote)
}

// isSidecar reports whether remote names a sidecar rather than a user entry.
func (f *Fs) isSidecar(remote string) bool {
	base := path.Base(strings.TrimSuffix(remote, "/"))
	return base == f.opt.SidecarPrefix || strings.HasPrefix(base, f.opt.SidecarPrefix+".")
}

// rejectReserved refuses to create the object remote because its name belongs to
// this backend.
//
// A payload accepted at a reserved name is not user data: the next metadata read
// parses it as the attributes of another entry (`<prefix>.<name>` in the sparse
// layout) or of a whole directory (`<prefix>` in the dir layout), so it can grant
// an arbitrary mode/uid/gid. `Put` is not the only way in - the VFS reaches
// `Move`, `DirMove`, `Copy` and `Mkdir` for `rename`, `mv` of a directory,
// `cp -p` and `mkdir`, all of which can name a reserved destination. The guard is
// therefore unconditional and installed on every mutator, not just on uploads
// (ADR 0014).
func (f *Fs) rejectReserved(remote string) error {
	if f.isSidecar(remote) {
		return fmt.Errorf("posixmeta: cannot write directly to reserved sidecar path %q", remote)
	}
	return nil
}

// validateSidecarPrefix rejects prefixes that cannot be used as an object name.
//
// The prefix names real objects (`<prefix>`, `<prefix>.<name>`, and in the dir
// layout the `<prefix>.tmp.*` staging and `<prefix>.corrupt.*` quarantine
// objects), so a value that is not a single well-formed path component would
// make those names ambiguous, unreachable, or escape the directory they belong
// to. Empty is accepted because NewFs substitutes the default before calling.
func validateSidecarPrefix(prefix string) error {
	switch {
	case prefix == "":
		return errors.New("posixmeta: 'sidecar_prefix' must not be empty")
	case prefix == "." || prefix == "..":
		return fmt.Errorf("posixmeta: 'sidecar_prefix' %q is not a usable object name", prefix)
	case strings.ContainsAny(prefix, "/\x00"):
		return errors.New("posixmeta: 'sidecar_prefix' must not contain '/' or NUL")
	case prefix != strings.TrimSpace(prefix):
		return errors.New("posixmeta: 'sidecar_prefix' must not have leading or trailing whitespace")
	}
	return nil
}

// sidecarTarget returns the entry a sidecar belongs to. Sidecars and their
// entries share a directory, so this is a purely local mapping. ok is false for
// non-sidecars and for the base root's own sidecar, which has no entry name.
func (f *Fs) sidecarTarget(remote string) (target string, ok bool) {
	if f.dirMode {
		return "", false // the dir layout has no per-entry sidecars
	}
	clean := strings.Trim(strings.TrimSuffix(remote, "/"), "/")
	base := path.Base(clean)
	prefix := f.opt.SidecarPrefix + "."
	if !strings.HasPrefix(base, prefix) {
		return "", false
	}
	name := strings.TrimPrefix(base, prefix)
	if name == "" {
		return "", false
	}
	dir := path.Dir(clean)
	if dir == "." {
		return name, true
	}
	return dir + "/" + name, true
}

// isLinkRemote reports whether remote is a rclone link object name.
func isLinkRemote(remote string) bool {
	return strings.HasSuffix(remote, fs.LinkSuffix)
}

// List lists objects and directories, hiding sidecar files and wrapping returned entries.
//
// The raw listing already contains the sibling sidecars, so it is used to prime
// the sidecar cache: entries without a sidecar are remembered as "absent" for
// free and the sidecars that do exist are fetched concurrently while the listing
// is being wrapped. That removes most of the per-entry remote round-trips that a
// stat on a large directory would otherwise cost.
//
// With proxy_links the same listing is enough to materialise symlinks: a sidecar
// whose entry has no payload but carries a `symlink` attribute is published as
// the `<name>.rclonelink` object the VFS expects.
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	if f.dirMode {
		return f.listMap(ctx, dir)
	}
	entries, err := f.wrapped.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	if err := f.checkDirEvidence(entries); err != nil {
		return nil, err
	}

	present := make(map[string]struct{}, len(entries))
	sidecarFor := make(map[string]string, len(entries))
	for _, entry := range entries {
		remote := entry.Remote()
		if f.isSidecar(remote) {
			if target, ok := f.sidecarTarget(remote); ok {
				sidecarFor[target] = remote
			}
			continue
		}
		present[remote] = struct{}{}
	}

	var links map[string]sidecarLink
	if f.opt.ProxyLinks {
		candidates := make(map[string]struct{}, len(sidecarFor))
		for target := range sidecarFor {
			if _, ok := present[target]; !ok {
				candidates[target] = struct{}{} // no payload: may be a proxied link
			} else if _, ok := present[target+fs.LinkSuffix]; ok {
				candidates[target] = struct{}{} // sidecar may shadow a real link payload
			}
		}
		links = f.resolveLinkCandidates(ctx, candidates)
	}

	out := make(fs.DirEntries, 0, len(entries)+len(links))
	var prefetch, absent []string
	for _, entry := range entries {
		remote := entry.Remote()
		if f.isSidecar(remote) {
			if f.opt.HideSidecars {
				continue
			}
		} else {
			absRemote := f.absRemote(remote)
			if _, ok := sidecarFor[remote]; ok {
				prefetch = append(prefetch, absRemote)
			} else {
				absent = append(absent, absRemote)
			}
			if isLinkRemote(remote) {
				if _, shadowed := links[strings.TrimSuffix(remote, fs.LinkSuffix)]; shadowed {
					// A proxied symlink takes precedence over a stale payload.
					continue
				}
			}
		}
		switch x := entry.(type) {
		case fs.Object:
			out = append(out, f.wrapObject(x))
		case fs.Directory:
			out = append(out, f.wrapDirectory(x))
		default:
			out = append(out, entry)
		}
	}
	if len(links) > 0 {
		targets := make([]string, 0, len(links))
		for target := range links {
			targets = append(targets, target)
		}
		sort.Strings(targets)
		for _, target := range targets {
			out = append(out, f.newLinkObjectFromSidecar(links[target]))
		}
	}
	f.primeNegatives(absent)
	f.prefetchSidecars(prefetch)
	return out, nil
}

// ListR lists dir recursively, hiding sidecars and wrapping the returned
// entries. It delegates to the wrapped backend's ListR so recursive walks (copy,
// check, size, ncdu) keep the wrapped backend's bulk-listing performance.
//
// Recursive batches can split a directory, so sidecar presence is resolved from
// the cache (warmed by List and by the sidecars in the batch) instead of from
// "no sibling sidecar in this batch".
func (f *Fs) ListR(ctx context.Context, dir string, callback fs.ListRCallback) error {
	if f.dirMode {
		return f.listRMap(ctx, dir, callback)
	}
	seenLinks := make(map[string]struct{})
	wrapped := func(entries fs.DirEntries) error {
		if err := f.checkDirEvidence(entries); err != nil {
			return err
		}
		var links map[string]sidecarLink
		if f.opt.ProxyLinks {
			candidates := make(map[string]struct{}, len(entries))
			for _, entry := range entries {
				remote := entry.Remote()
				if f.isSidecar(remote) {
					if target, ok := f.sidecarTarget(remote); ok {
						candidates[target] = struct{}{}
					}
					continue
				}
				if isLinkRemote(remote) {
					if target := strings.TrimSuffix(remote, fs.LinkSuffix); target != "" {
						candidates[target] = struct{}{}
					}
				}
			}
			links = f.resolveLinkCandidates(ctx, candidates)
		}

		out := make(fs.DirEntries, 0, len(entries)+len(links))
		for _, entry := range entries {
			remote := entry.Remote()
			if f.isSidecar(remote) {
				if f.opt.HideSidecars {
					continue
				}
			} else if isLinkRemote(remote) {
				if _, shadowed := links[strings.TrimSuffix(remote, fs.LinkSuffix)]; shadowed {
					continue
				}
			}
			switch x := entry.(type) {
			case fs.Object:
				out = append(out, f.wrapObject(x))
			case fs.Directory:
				out = append(out, f.wrapDirectory(x))
			default:
				out = append(out, entry)
			}
		}
		if len(links) > 0 {
			targets := make([]string, 0, len(links))
			for target := range links {
				targets = append(targets, target)
			}
			sort.Strings(targets)
			for _, target := range targets {
				link := links[target]
				if _, done := seenLinks[link.remote]; done {
					continue
				}
				seenLinks[link.remote] = struct{}{}
				out = append(out, f.newLinkObjectFromSidecar(link))
			}
		}
		if len(out) == 0 {
			return nil
		}
		return callback(out)
	}

	if do := f.wrapped.Features().ListR; do != nil {
		return do(ctx, dir, wrapped)
	}
	return f.listRecurse(ctx, dir, wrapped)
}

// listRecurse is the fallback used when the wrapped backend has no ListR.
func (f *Fs) listRecurse(ctx context.Context, dir string, callback func(fs.DirEntries) error) error {
	entries, err := f.wrapped.List(ctx, dir)
	if err != nil {
		return err
	}
	batch := make(fs.DirEntries, 0, len(entries))
	var subdirs []string
	for _, entry := range entries {
		if d, ok := entry.(fs.Directory); ok {
			subdirs = append(subdirs, d.Remote())
		}
		batch = append(batch, entry)
	}
	if len(batch) > 0 {
		if err := callback(batch); err != nil {
			return err
		}
	}
	for _, sub := range subdirs {
		if err := f.listRecurse(ctx, sub, callback); err != nil {
			return err
		}
	}
	return nil
}

// ChangeNotify forwards change notifications from the wrapped remote and
// invalidates the affected sidecar cache entries so externally modified
// metadata is re-read promptly.
func (f *Fs) ChangeNotify(ctx context.Context, notifyFunc func(string, fs.EntryType), pollIntervalChan <-chan time.Duration) {
	do := f.wrapped.Features().ChangeNotify
	if do == nil {
		fs.Infof(f, "wrapped remote does not support change notification; relying on --dir-cache-time and cache_ttl")
		return
	}
	do(ctx, func(remote string, entryType fs.EntryType) {
		f.invalidateChangeAbs(f.absRemote(strings.TrimSuffix(remote, "/")), entryType)
		notifyFunc(remote, entryType)
	}, pollIntervalChan)
}

// invalidateChangeAbs drops the cached metadata that a wrapped change
// notification can affect.
//
// A directory's own attributes are the baseline everything below it inherits, so
// a directory event invalidates that directory's subtree. An object event does
// not: a payload write never changes a resolved POSIX attribute, and the subtree
// walk is a full cache scan, which a poll of a busy directory would pay once per
// changed file. The exception is a notification for a metadata sidecar (another
// process or mount doing `chmod`/`chown`): that looks like an object event but
// does change the entry it belongs to - and, when that entry is a directory, its
// whole subtree.
func (f *Fs) invalidateChangeAbs(absRemote string, entryType fs.EntryType) {
	switch entryType {
	case fs.EntryDirectory:
		f.invalidateCacheAbs(absRemote)
		f.invalidateSubtree(absRemote)
		return
	case fs.EntryObject:
		if !f.isSidecar(absRemote) {
			// A payload write. Its metadata, if it carried any, is applied to the
			// sidecar (sparse) or the directory map (dir), and that object write
			// arrives as its own notification, so nothing cached here can be
			// stale. In the dir layout there is nothing per entry to drop at all.
			if f.dirMode {
				return
			}
			f.invalidateCacheAbs(absRemote)
			return
		}
		// Sidecar, map, staging or quarantine object: drop what it describes.
		f.invalidateCacheAbs(absRemote)
		if target, ok := f.sidecarTarget(absRemote); ok {
			f.invalidateCacheAbs(target)
			f.invalidateSubtree(target)
			return
		}
		if !f.dirMode && path.Base(strings.TrimSuffix(absRemote, "/")) == f.opt.SidecarPrefix {
			// The base root's own sidecar (`<prefix>` inside the root).
			f.invalidateCacheAbs("")
			f.invalidateSubtree("")
		}
		return
	}
	// Unknown entry type: stay conservative, a new kind of event must not serve
	// stale metadata.
	f.invalidateCacheAbs(absRemote)
	f.invalidateSubtree(absRemote)
}

// DirCacheFlush asks the wrapped remote to flush its directory cache.
func (f *Fs) DirCacheFlush() {
	if do := f.wrapped.Features().DirCacheFlush; do != nil {
		do()
	}
}

// About returns the usage of the wrapped remote.
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	if do := f.wrapped.Features().About; do != nil {
		return do(ctx)
	}
	return nil, fs.ErrorNotImplemented
}

// NewObject finds the object at remote and wraps it with POSIX metadata support.
//
// With proxy_links a `<name>.rclonelink` remote is served from the sidecar that
// stores the symlink target; a real payload of that name (legacy links, or a
// file that happens to end in .rclonelink) is only used when no such sidecar
// exists.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	if f.opt.HideSidecars && f.isSidecar(remote) {
		return nil, fs.ErrorObjectNotFound
	}
	if f.opt.ProxyLinks && isLinkRemote(remote) {
		obj, err := f.newLinkObject(ctx, remote)
		if err != nil || obj != nil {
			return obj, err
		}
	}
	obj, err := f.wrapped.NewObject(ctx, remote)
	if err != nil {
		return nil, err
	}
	return f.wrapObject(obj), nil
}

// Put uploads a new file and writes a sparse sidecar only if incoming metadata differs from defaults.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.putObject(ctx, in, src, options, false)
}

// PutUnchecked is Put without duplicate checking, so same-remote copies keep
// using the wrapped backend's unchecked upload path.
func (f *Fs) PutUnchecked(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.putObject(ctx, in, src, options, true)
}

func (f *Fs) putObject(ctx context.Context, in io.Reader, src fs.ObjectInfo, options []fs.OpenOption, unchecked bool) (fs.Object, error) {
	remote := src.Remote()
	// Reserved names belong to this backend, never to user data: a payload
	// uploaded to a sidecar path would be parsed as an entry's metadata and
	// could grant arbitrary mode/uid/gid, so the guard is unconditional.
	// hide_sidecars only controls whether existing sidecars are visible.
	if err := f.rejectReserved(remote); err != nil {
		return nil, err
	}
	// A symlink is stored in its sidecar, not as a payload object.
	if f.opt.ProxyLinks && isLinkRemote(remote) {
		return f.putLink(ctx, in, src, options, remote)
	}

	var (
		wrappedObj fs.Object
		err        error
	)
	if do := f.wrapped.Features().PutUnchecked; unchecked && do != nil {
		wrappedObj, err = do(ctx, in, src, options...)
	} else {
		wrappedObj, err = f.wrapped.Put(ctx, in, src, options...)
	}
	if err != nil {
		return nil, err
	}

	po := f.wrapObject(wrappedObj)
	if err := f.afterPut(ctx, remote, src, options); err != nil {
		// The payload is safely uploaded; report the metadata problem without
		// failing the transfer, but make it visible.
		fs.CountError(ctx, err)
		fs.Errorf(f, "posixmeta: metadata not applied to %q: %v", remote, err)
	}
	return po, nil
}

// afterPut reconciles the sidecar with a freshly uploaded object.
//
// With overwrite_metadata=preserve (the default) the previous object's sidecar
// is kept unless the incoming write carries POSIX metadata, because the VFS
// writeback path re-uploads a file without repeating its mode/owner and losing
// them would be worse. With overwrite_metadata=reset a stale sidecar is dropped
// so that `rclone copy` cannot apply the previous object's mode/owner to new
// content.
func (f *Fs) afterPut(ctx context.Context, remote string, src fs.ObjectInfo, options []fs.OpenOption) error {
	meta, err := fs.GetMetadataOptions(ctx, f.wrapped, src, options)
	if err != nil {
		fs.Debugf(f, "posixmeta: cannot read incoming metadata for %q: %v", remote, err)
		meta = nil
	}

	hasPOSIX := hasPOSIXMetadata(meta)
	if !hasPOSIX && f.opt.OverwriteMetadata != overwriteMetadataReset {
		return nil
	}

	// A fresh upload is a new object: resolve from defaults and apply only the
	// attributes carried by the write.
	fresh := resolvedMeta{
		mode: f.defaultMode(ctx, f.absRemote(remote), false),
		uid:  f.defaultUID,
		gid:  f.defaultGID,
	}
	touched, _, err := applyPOSIXAttrs(&fresh, meta, true)
	if err != nil {
		return err
	}
	var sc *sidecarData
	if touched {
		sc = f.buildSparseSidecar(ctx, remote, false, fresh)
	}
	return f.scheduleSidecarUpdate(ctx, remote, sc)
}

// Mkdir creates a directory on the wrapped remote.
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	// A directory at a reserved name would collide with the sidecars (in the dir
	// layout the bare prefix *is* the directory's map), so it is refused like a
	// payload write.
	if err := f.rejectReserved(dir); err != nil {
		return err
	}
	if err := f.wrapped.Mkdir(ctx, dir); err != nil {
		return err
	}
	// Any cached sidecar resolution for a previously existing entry is stale.
	f.quiesceAbs(ctx, f.absRemote(dir))
	f.invalidateCache(dir)
	return nil
}

// MkdirMetadata creates a directory and stores its POSIX metadata in a sidecar.
// It is what makes `rclone copy --metadata` (and sync) preserve directory
// mode/uid/gid instead of dropping them.
func (f *Fs) MkdirMetadata(ctx context.Context, dir string, metadata fs.Metadata) (fs.Directory, error) {
	if err := f.rejectReserved(dir); err != nil {
		return nil, err
	}
	posixMeta, passthrough := splitPOSIXMetadata(metadata)

	var wrappedDir fs.Directory
	if do := f.wrapped.Features().MkdirMetadata; do != nil {
		d, err := do(ctx, dir, passthrough)
		if err != nil {
			return nil, err
		}
		wrappedDir = d
	} else {
		if err := f.Mkdir(ctx, dir); err != nil {
			return nil, err
		}
		wrappedDir = &staticDir{remote: dir, when: time.Now().UTC(), fsInfo: f}
	}

	pd := &posixDirectory{Directory: wrappedDir, f: f}
	if len(posixMeta) > 0 {
		if err := pd.SetMetadata(ctx, posixMeta); err != nil {
			return nil, err
		}
	}
	return pd, nil
}

// Copy copies src to remote on the wrapped remote, keeping the sidecar in sync.
// It preserves the wrapped backend's server-side copy instead of degrading to a
// download plus re-upload.
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	if err := f.rejectReserved(remote); err != nil {
		return nil, err
	}
	if lo, ok := src.(*posixLinkObject); ok && f.opt.ProxyLinks {
		return f.copyLink(ctx, lo, remote)
	}

	doCopy := f.wrapped.Features().Copy
	if doCopy == nil {
		return nil, fs.ErrorCantCopy
	}

	// Sidecars are addressed relative to the wrapped base root, so take the
	// source's base root when it belongs to another posixmeta instance.
	srcBase, srcRoot := f.base, f.root
	if po, ok := src.(*posixObject); ok {
		srcBase, srcRoot = po.f.base, po.f.root
		if po.f == f {
			if err := f.flushPending(ctx, src.Remote()); err != nil {
				return nil, err
			}
		}
	}

	copied, err := doCopy(ctx, unwrapObject(src), remote)
	if err != nil {
		return nil, err
	}

	srcAbs := joinRootRemote(srcRoot, src.Remote())
	dstAbs := f.absRemote(remote)
	// A debounced update for the destination describes the object we just
	// replaced, so it must not be written on top of the copied metadata.
	f.quiesceAbs(ctx, dstAbs)

	var sc *sidecarData
	var modTime time.Time
	if po, ok := src.(*posixObject); ok {
		sc, modTime, err = po.f.getSidecarInfoAbs(ctx, joinRootRemote(po.f.root, src.Remote()))
	} else {
		sc, modTime, _, err = readSidecarObject(ctx, srcBase, f.sidecarRemote(srcAbs))
	}
	if err != nil {
		return nil, err
	}
	if sc != nil {
		if err := f.persistSidecarAbs(ctx, dstAbs, sc); err != nil {
			return nil, fmt.Errorf("posixmeta: copy sidecar to %q: %w", remote, err)
		}
		f.putCacheAt(dstAbs, sc, modTime)
	} else if err := f.deleteSidecarAbsImmediate(ctx, dstAbs); err != nil {
		fs.Debugf(f, "posixmeta: cannot remove stale sidecar for %q: %v", remote, err)
	}
	return f.wrapObject(copied), nil
}

// Rmdir removes an empty directory and cleans up its directory sidecar.
//
// Sidecars are hidden from listings, so a directory whose only remaining remote
// objects are orphaned sidecars would otherwise fail with an opaque "directory
// not empty" that `rclone ls` cannot explain. Those leftovers are removed and
// the rmdir is retried once.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	if f.dirMode {
		return f.rmdirMap(ctx, dir)
	}
	// Settle the subtree first: a queued writeback for a child would otherwise
	// re-create the directory after it has been removed (on backends that
	// create parent directories implicitly), and cancelling those updates
	// instead would lose metadata of children that still exist when the rmdir
	// below fails.
	if err := f.flushPrefixPending(ctx, dir); err != nil {
		return err
	}
	f.quiescePrefix(ctx, dir)

	err := f.wrapped.Rmdir(ctx, dir)
	if err != nil {
		if removed, oerr := f.removeOrphanSidecars(ctx, dir); oerr == nil && removed > 0 {
			if rerr := f.wrapped.Rmdir(ctx, dir); rerr == nil {
				err = nil
			}
		}
	}
	if err != nil {
		return err
	}

	f.invalidatePrefix(dir)
	if derr := f.deleteSidecarImmediate(ctx, dir); derr != nil {
		fs.Debugf(f, "posixmeta: cannot remove directory sidecar for %q: %v", dir, derr)
	}
	return nil
}

// removeOrphanSidecars deletes sidecars in dir whose payload no longer exists.
// A sidecar that stores a proxied symlink is the entry's only storage, so it is
// never treated as an orphan.
func (f *Fs) removeOrphanSidecars(ctx context.Context, dir string) (removed int, err error) {
	entries, err := f.wrapped.List(ctx, dir)
	if err != nil {
		return 0, err
	}
	names := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		names[entry.Remote()] = struct{}{}
	}
	for _, entry := range entries {
		remote := entry.Remote()
		target, ok := f.sidecarTarget(remote)
		if !ok {
			continue
		}
		if _, ok := names[target]; ok {
			continue // the entry itself still exists, keep its metadata
		}
		if f.opt.ProxyLinks {
			sc, err := f.getSidecar(ctx, target)
			if err != nil {
				fs.Debugf(f, "posixmeta: cannot check orphan sidecar %q: %v", remote, err)
				continue
			}
			if sc != nil && sc.Symlink != "" {
				continue // the sidecar is the proxied symlink's payload
			}
		}
		obj, ok := entry.(fs.Object)
		if !ok {
			continue
		}
		if rerr := obj.Remove(ctx); rerr != nil {
			fs.CountError(ctx, rerr)
			fs.Debugf(f, "posixmeta: cannot remove orphan sidecar %q: %v", remote, rerr)
			continue
		}
		f.invalidateCacheAbs(f.absRemote(target))
		removed++
	}
	return removed, nil
}

// Purge deletes a directory and all its contents (including sidecars).
func (f *Fs) Purge(ctx context.Context, dir string) error {
	absDir := f.absRemote(dir)
	f.quiescePrefix(ctx, dir)

	if do := f.wrapped.Features().Purge; do != nil {
		err := do(ctx, dir)
		if err == nil {
			f.invalidatePrefix(dir)
			if derr := f.deleteSidecarAbsImmediate(ctx, absDir); derr != nil {
				fs.Debugf(f, "posixmeta: cannot remove directory sidecar for %q: %v", dir, derr)
			}
			return nil
		}
		if !errors.Is(err, fs.ErrorCantPurge) {
			return err
		}
		// Fall through to the local purge, which also removes sidecars that
		// operations.Purge's generic fallback cannot see.
	}

	if err := f.purgeRecurse(ctx, dir); err != nil {
		return err
	}
	f.invalidatePrefix(dir)
	if derr := f.deleteSidecarAbsImmediate(ctx, absDir); derr != nil {
		fs.Debugf(f, "posixmeta: cannot remove directory sidecar for %q: %v", dir, derr)
	}
	return nil
}

// purgeRecurse removes every raw object (payloads and sidecars) below dir and
// then the directories themselves.
func (f *Fs) purgeRecurse(ctx context.Context, dir string) error {
	entries, err := f.wrapped.List(ctx, dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch x := entry.(type) {
		case fs.Directory:
			if err := f.purgeRecurse(ctx, x.Remote()); err != nil {
				return err
			}
		case fs.Object:
			if err := x.Remove(ctx); err != nil {
				return err
			}
		}
	}
	err = f.wrapped.Rmdir(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil
	}
	return err
}

// Move moves/renames an object along with its sidecar file if present.
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	// Renaming a payload onto a reserved name would hand the entry's metadata to
	// whoever wrote the payload: the object at `.posixmeta.x` *is* x's sidecar.
	if err := f.rejectReserved(remote); err != nil {
		return nil, err
	}
	if lo, ok := src.(*posixLinkObject); ok && f.opt.ProxyLinks {
		return f.moveLink(ctx, lo, remote)
	}

	doMove := f.wrapped.Features().Move
	if doMove == nil {
		return nil, fs.ErrorCantMove
	}

	srcRemote := src.Remote()
	srcAbs := f.absRemote(srcRemote)
	dstAbs := f.absRemote(remote)

	// The source sidecar must be up to date before it is moved, and a pending
	// update for the destination describes the object being replaced.
	if err := f.flushPending(ctx, srcRemote); err != nil {
		return nil, err
	}
	// A queued or in-flight writeback for the destination describes the object
	// being replaced, so it must not run after the sidecar move below.
	f.quiesceAbs(ctx, dstAbs)

	movedRaw, err := doMove(ctx, unwrapObject(src), remote)
	if err != nil {
		return nil, err
	}

	srcSidecar := f.sidecarRemote(srcAbs)
	dstSidecar := f.sidecarRemote(dstAbs)
	movedSidecar, merr := f.moveSidecarAbs(ctx, srcAbs, dstAbs, srcSidecar, dstSidecar)
	if merr != nil {
		fs.CountError(ctx, merr)
		fs.Errorf(f, "posixmeta: failed to move sidecar %q -> %q: %v", srcSidecar, dstSidecar, merr)
	}
	// Without source metadata the destination must not keep the metadata of the
	// object it just replaced. A failed move is not "no source metadata": the
	// metadata is still at the source, so deleting the destination's copy would
	// lose it entirely.
	if !movedSidecar && merr == nil {
		if derr := f.deleteSidecarAbsImmediate(ctx, dstAbs); derr != nil {
			fs.Debugf(f, "posixmeta: cannot remove stale sidecar for %q: %v", remote, derr)
		}
	}

	// The map states were maintained by mapApply, so a dir-layout move leaves
	// nothing stale to drop; a sparse sidecar entry is small and cheap to drop.
	f.invalidateAfterLocalMutation(srcAbs)
	f.invalidateAfterLocalMutation(dstAbs)
	return f.wrapObject(movedRaw), nil
}

// DirMove moves/renames a directory along with its directory-level sidecar.
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	if err := f.rejectReserved(dstRemote); err != nil {
		return err
	}
	doDirMove := f.wrapped.Features().DirMove
	if doDirMove == nil {
		return fs.ErrorCantDirMove
	}

	wrappedSrc := src
	srcRoot := ""
	srcBase := f.base
	if pmSrc, ok := src.(*Fs); ok {
		wrappedSrc = pmSrc.wrapped
		srcRoot = pmSrc.root
		srcBase = pmSrc.base
	}

	// Persist metadata for the tree before it moves, otherwise unflushed updates
	// would be written back to the now nonexistent source path.
	if err := f.flushPrefixPending(ctx, srcRemote); err != nil {
		return err
	}

	if err := doDirMove(ctx, wrappedSrc, srcRemote, dstRemote); err != nil {
		return err
	}

	// Move the directory's own metadata (`<parent>/.posixmeta.<dir>` or the key in
	// the parent directory map) if one exists. Paths are base-relative so a moved
	// root directory keeps its metadata, which lives just outside the wrapped
	// root.
	srcDirAbs := joinRootRemote(srcRoot, srcRemote)
	dstDirAbs := f.absRemote(dstRemote)
	if srcBase == f.base {
		if _, merr := f.moveSidecarAbs(ctx, srcDirAbs, dstDirAbs, f.sidecarRemote(srcDirAbs), f.sidecarRemote(dstDirAbs)); merr != nil {
			fs.CountError(ctx, merr)
			fs.Errorf(f, "posixmeta: failed to move dir sidecar %q -> %q: %v", srcDirAbs, dstDirAbs, merr)
		}
	} else if doMove := srcBase.Features().Move; doMove != nil {
		srcSidecar := f.sidecarRemote(srcDirAbs)
		dstSidecar := f.sidecarRemote(dstDirAbs)
		if scObj, err := srcBase.NewObject(ctx, srcSidecar); err == nil {
			if _, mvErr := doMove(ctx, scObj, dstSidecar); mvErr != nil {
				fs.CountError(ctx, mvErr)
				fs.Errorf(f, "posixmeta: failed to move dir sidecar %q -> %q: %v", srcSidecar, dstSidecar, mvErr)
			}
		}
	}

	f.quiescePrefix(ctx, srcRemote)
	f.quiescePrefix(ctx, dstRemote)
	f.invalidatePrefix(srcRemote)
	f.invalidatePrefix(dstRemote)
	return nil
}

// DirSetModTime sets directory mtime on the wrapped remote if supported.
func (f *Fs) DirSetModTime(ctx context.Context, dir string, modTime time.Time) error {
	if do := f.wrapped.Features().DirSetModTime; do != nil {
		return do(ctx, dir, modTime)
	}
	return fs.ErrorNotImplemented
}

// CleanUp flushes any pending debounced sidecar writes and delegates CleanUp to wrapped remote.
func (f *Fs) CleanUp(ctx context.Context) error {
	flushErr := f.flushAllPending(ctx)
	if flushErr != nil {
		fs.CountError(ctx, flushErr)
	}
	if do := f.wrapped.Features().CleanUp; do != nil {
		if err := do(ctx); err != nil && flushErr == nil {
			return err
		}
	}
	return flushErr
}

// Shutdown flushes debounced sidecar updates and stops the writeback workers.
//
// rclone calls Shutdown when the Fs leaves the fs cache. Because a `rclone
// mount` process does not evict its Fs on unmount, the same flush is also
// registered with lib/atexit (see registerExitFlush), so a chmod immediately
// followed by an unmount is still persisted.
func (f *Fs) Shutdown(ctx context.Context) error {
	// Refuse new queue entries first: any update arriving during shutdown is
	// then persisted synchronously instead of landing in a queue that will never
	// be drained.
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()

	flushErr := f.flushAllPending(ctx)
	f.stopWriteback()
	unregisterExitFlush(f)

	// Stop the background prefetch: it only warms a cache, so a listing may
	// abandon it, but no goroutine may outlive the Fs. The wait is bounded
	// because a prefetch may be blocked in a remote read.
	if f.cancelPrefetch != nil {
		f.cancelPrefetch()
	}
	pctx, pcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	if err := f.waitPrefetch(pctx); err != nil {
		fs.Debugf(f, "posixmeta: sidecar prefetch still running at shutdown: %v", err)
	}
	pcancel()

	if flushErr != nil {
		fs.CountError(ctx, flushErr)
	}
	return flushErr
}

// atexitFlushTimeout bounds the final flush performed while the process exits.
const atexitFlushTimeout = 30 * time.Second

var (
	liveFsMu     sync.Mutex
	liveFs       = map[*Fs]struct{}{}
	exitFlushOne sync.Once
)

// registerExitFlush arranges for this Fs to flush its debounced updates when the
// process exits, including on SIGINT/SIGTERM.
func (f *Fs) registerExitFlush() {
	exitFlushOne.Do(func() {
		atexit.Register(func() { flushLiveFs() })
	})
	liveFsMu.Lock()
	liveFs[f] = struct{}{}
	liveFsMu.Unlock()
}

// unregisterExitFlush stops the exit handler from flushing an Fs which has been
// shut down already.
func unregisterExitFlush(f *Fs) {
	liveFsMu.Lock()
	delete(liveFs, f)
	liveFsMu.Unlock()
}

// flushLiveFs flushes every live Fs that still has debounced sidecar updates.
func flushLiveFs() {
	liveFsMu.Lock()
	pending := make([]*Fs, 0, len(liveFs))
	for f := range liveFs {
		pending = append(pending, f)
	}
	liveFsMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), atexitFlushTimeout)
	defer cancel()
	for _, f := range pending {
		f.mu.Lock()
		queued := len(f.pending)
		f.mu.Unlock()
		if queued == 0 && len(f.mapDirtyDirs()) == 0 {
			continue
		}
		if err := f.flushAllPending(ctx); err != nil {
			fs.Errorf(f, "posixmeta: could not flush %d sidecar update(s) on exit: %v", queued, err)
		}
	}
}

// Command allows calling backend-specific helpers such as `setmeta` for testing and tooling.
// Example: rclone backend setmeta pm_local: hello.txt -o mode=0750 -o uid=1001 -o gid=2002
func (f *Fs) Command(ctx context.Context, name string, arg []string, opt map[string]string) (any, error) {
	switch name {
	case "cachestats":
		return f.cacheStatsSnapshot(), nil
	case "repair":
		if !f.dirMode {
			return nil, fmt.Errorf("posixmeta: repair requires sidecar_layout=dir (this remote uses %q, whose sidecars are self-contained)", layoutSparse)
		}
		return f.repairCommand(ctx, arg, opt)
	case "setmeta":
		if len(arg) < 1 {
			return nil, errors.New("posixmeta: setmeta requires a target remote path argument")
		}
		target := strings.Trim(arg[0], "/")
		meta := make(fs.Metadata, len(opt))
		for k, v := range opt {
			meta[k] = v
		}
		obj, objErr := f.NewObject(ctx, target)
		switch {
		case objErr != nil && !errors.Is(objErr, fs.ErrorObjectNotFound) && !errors.Is(objErr, fs.ErrorIsDir):
			// A transient or permission failure must not silently degrade into
			// directory metadata for a path that is really an object.
			return nil, objErr
		case objErr == nil:
			type metadataObject interface {
				fs.Metadataer
				fs.SetMetadataer
			}
			mo, ok := obj.(metadataObject)
			if !ok {
				return nil, fmt.Errorf("posixmeta: object %q cannot store metadata", target)
			}
			if err := mo.SetMetadata(ctx, meta); err != nil {
				return nil, err
			}
			if flushErr := f.flushPending(ctx, target); flushErr != nil {
				return nil, flushErr
			}
			return mo.Metadata(ctx)
		}
		// A proxied symlink can be created (or edited) through setmeta when its
		// sidecar does not exist yet.
		if f.opt.ProxyLinks && isLinkRemote(target) {
			if linkTarget, ok := lookupMetadata(meta, "symlink"); ok && linkTarget != "" {
				if err := f.storeLink(ctx, target, linkTarget, meta); err != nil {
					return nil, err
				}
				obj, err := f.NewObject(ctx, target)
				if err != nil {
					return nil, err
				}
				mo, ok := obj.(fs.Metadataer)
				if !ok {
					return nil, fmt.Errorf("posixmeta: object %q cannot report metadata", target)
				}
				return mo.Metadata(ctx)
			}
		}
		// Fallback to directory if not an object.
		pd := &posixDirectory{Directory: &staticDir{remote: target, when: time.Now().UTC(), fsInfo: f}, f: f}
		if err := pd.SetMetadata(ctx, meta); err != nil {
			return nil, err
		}
		if flushErr := f.flushPending(ctx, target); flushErr != nil {
			return nil, flushErr
		}
		return pd.Metadata(ctx)
	default:
		if do := f.wrapped.Features().Command; do != nil {
			return do(ctx, name, arg, opt)
		}
		return nil, fs.ErrorCommandNotFound
	}
}

var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.Wrapper         = (*Fs)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.Copier          = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.Purger          = (*Fs)(nil)
	_ fs.CleanUpper      = (*Fs)(nil)
	_ fs.Shutdowner      = (*Fs)(nil)
	_ fs.ListRer         = (*Fs)(nil)
	_ fs.ChangeNotifier  = (*Fs)(nil)
	_ fs.DirCacheFlusher = (*Fs)(nil)
	_ fs.Abouter         = (*Fs)(nil)
	_ fs.MkdirMetadataer = (*Fs)(nil)
	_ fs.PutUncheckeder  = (*Fs)(nil)
	_ fs.DirSetModTimer  = (*Fs)(nil)
	_ fs.Commander       = (*Fs)(nil)
	_ fs.Object          = (*posixObject)(nil)
	_ fs.ObjectUnWrapper = (*posixObject)(nil)
	_ fs.Metadataer      = (*posixObject)(nil)
	_ fs.SetMetadataer   = (*posixObject)(nil)
	_ fs.Directory       = (*posixDirectory)(nil)
	_ fs.Metadataer      = (*posixDirectory)(nil)
	_ fs.SetMetadataer   = (*posixDirectory)(nil)
)
