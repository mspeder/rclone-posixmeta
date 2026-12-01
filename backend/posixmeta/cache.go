// Bounded LRU cache of resolved sidecars and its observers (negative priming,
// prefetch, invalidation, cachestats).
package posixmeta

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
)

// cacheEntrySize estimates the memory cost of caching one sidecar resolution.
func cacheEntrySize(absRemote string, sc *sidecarData) int64 {
	size := int64(cacheEntryOverhead + len(absRemote))
	if sc == nil {
		return size
	}
	size += int64(len(sc.Mode) + len(sc.Symlink) + len(sc.BTime))
	if sc.UID != nil {
		size += 4
	}
	if sc.GID != nil {
		size += 4
	}
	return size
}

func (f *Fs) putCache(absRemote string, sc *sidecarData) {
	f.putCacheAt(absRemote, sc, time.Now())
}

// putCacheAt is putCache with an explicit sidecar modification time.
func (f *Fs) putCacheAt(absRemote string, sc *sidecarData, modTime time.Time) {
	if f.dirMode {
		return // the map state already holds the update
	}
	f.mu.Lock()
	f.putCacheLocked(absRemote, sc, modTime)
	evicted, entries, bytes := f.evictCacheLocked(absRemote)
	f.mu.Unlock()

	if evicted > 0 {
		fs.Debugf(f, "sidecar cache evicted %d entries (entries=%d max_entries=%d bytes=%d max_bytes=%d)",
			evicted, entries, f.opt.CacheMaxEntries, bytes, int64(f.opt.CacheMaxSize))
	}
}

// putCacheLocked inserts or refreshes one cache entry. It is split from putCache
// so callers that already hold f.mu (listing priming) do not need to re-lock.
func (f *Fs) putCacheLocked(absRemote string, sc *sidecarData, modTime time.Time) {
	ttl := time.Duration(f.opt.CacheTTL)
	if ttl <= 0 {
		return
	}
	size := cacheEntrySize(absRemote, sc)
	data := cloneSidecar(sc)
	expiresAt := time.Now().Add(ttl)

	if ce, ok := f.cache[absRemote]; ok {
		f.cacheBytes += size - ce.size
		ce.data = data
		ce.modTime = modTime
		ce.expiresAt = expiresAt
		ce.size = size
		if ce.elem != nil {
			f.cacheLRU.MoveToBack(ce.elem)
		}
		return
	}
	elem := f.cacheLRU.PushBack(absRemote)
	f.cache[absRemote] = &cacheEntry{
		data:      data,
		modTime:   modTime,
		expiresAt: expiresAt,
		size:      size,
		elem:      elem,
	}
	f.cacheBytes += size
}

// primeNegative records that absRemote has no sidecar, using information already
// obtained from a directory listing instead of a per-entry remote read. A live
// positive entry is never downgraded.
func (f *Fs) primeNegative(absRemote string) {
	f.primeNegatives([]string{absRemote})
}

// primeNegatives is primeNegative for a whole listing, in a single pass over the
// cache lock. Taking f.mu (and running the eviction check) once per entry made a
// directory read of thousands of entries spend most of its time in lock
// acquisition.
func (f *Fs) primeNegatives(absRemotes []string) {
	if f.dirMode {
		return // maps are cached as a whole by mapStateFor
	}
	if f.opt.CacheTTL <= 0 || len(absRemotes) == 0 {
		return
	}
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, absRemote := range absRemotes {
		if ce, ok := f.cache[absRemote]; ok && now.Before(ce.expiresAt) {
			continue
		}
		f.putCacheLocked(absRemote, nil, time.Time{})
	}
	// keep is "" so the base root entry, which every ancestor walk touches, is
	// not the one evicted by a listing.
	f.evictCacheLocked("")
}

// maxPrefetchBatches bounds how many List calls may warm the cache at once. A
// listing never waits for a prefetch, so the limit protects the remote (and the
// memory) from an uncapped traversal of many large directories: beyond it the
// next listing simply skips its prefetch and entries are read on demand.
const maxPrefetchBatches = 2

// prefetchSidecars warms the sidecar cache for entries whose sidecar appeared in
// a listing, so the stats that follow a directory read are cache hits.
//
// It runs in the background: a listing must never wait for remote reads, and
// anything the prefetch has not covered yet is still read (and reported) by the
// on-demand path. The work is bounded in concurrency (prefetch_workers), in total
// size per listing, in the number of batches in flight, and by Shutdown.
func (f *Fs) prefetchSidecars(absRemotes []string) {
	if f.dirMode {
		return // one map read already covers the whole directory
	}
	n := f.opt.PrefetchWorkers
	if n <= 0 || len(absRemotes) == 0 || f.opt.CacheTTL <= 0 || f.prefetchSlots == nil {
		return
	}
	if n > len(absRemotes) {
		n = len(absRemotes)
	}
	// A directory with thousands of sidecars is rare; cap the work so one
	// listing cannot queue an unbounded number of reads. Entries beyond the cap
	// are read on demand.
	if limit := 64 * n; len(absRemotes) > limit {
		absRemotes = absRemotes[:limit]
	}

	select {
	case f.prefetchSlots <- struct{}{}:
	default:
		fs.Debugf(f, "posixmeta: %d sidecar prefetch batches already running; leaving %d sidecars to on-demand reads",
			maxPrefetchBatches, len(absRemotes))
		return
	}

	f.prefetchBG.Add(1)
	go func() {
		defer f.prefetchBG.Done()
		defer func() { <-f.prefetchSlots }()

		ctx, cancel := context.WithTimeout(f.prefetchCtx, 30*time.Second)
		defer cancel()
		// Failures are ignored: the on-demand path retries them and reports them.
		_ = runParallel(ctx, absRemotes, n, func(ctx context.Context, absRemote string) error {
			if _, err := f.getSidecarAbs(ctx, absRemote); err != nil && !errors.Is(err, context.Canceled) {
				fs.Debugf(f, "posixmeta: sidecar prefetch %q failed: %v", absRemote, err)
			}
			return nil
		})
	}()
}

// waitPrefetch blocks until the background prefetches queued so far have
// finished, or ctx is done. List does not wait for them; this is for Shutdown and
// tests.
func (f *Fs) waitPrefetch(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		f.prefetchBG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// evictCacheLocked enforces cache_max_entries and cache_max_size by dropping
// least recently used entries. keep is never evicted, so a single entry larger
// than the byte budget stays cached rather than thrashing on every lookup.
// Returns the number evicted plus the resulting occupancy.
func (f *Fs) evictCacheLocked(keep string) (evicted, entries int, bytes int64) {
	maxEntries := f.opt.CacheMaxEntries
	maxBytes := int64(f.opt.CacheMaxSize)
	for (maxEntries > 0 && len(f.cache) > maxEntries) || (maxBytes > 0 && f.cacheBytes > maxBytes) {
		victim, ok := f.lruVictimLocked(keep)
		if !ok {
			break
		}
		f.removeCacheEntryLocked(victim)
		evicted++
	}
	f.cacheStat.evictions += uint64(evicted)
	return evicted, len(f.cache), f.cacheBytes
}

// lruVictimLocked returns the least recently used key that is not keep.
//
// The boolean result matters: "" is the cache key of the base root entry (it is
// touched by every ancestor walk and therefore often sits at the LRU front), so
// an empty key cannot double as the "no victim" sentinel without stopping
// eviction while the cache is still over its caps.
func (f *Fs) lruVictimLocked(keep string) (string, bool) {
	for front := f.cacheLRU.Front(); front != nil; front = front.Next() {
		key, ok := front.Value.(string)
		if !ok {
			continue
		}
		if key == keep {
			continue
		}
		return key, true
	}
	return "", false
}

// removeCacheEntryLocked drops a single entry and keeps the LRU order and byte
// accounting consistent.
func (f *Fs) removeCacheEntryLocked(absRemote string) {
	ce, ok := f.cache[absRemote]
	if !ok {
		return
	}
	delete(f.cache, absRemote)
	if ce.elem != nil {
		f.cacheLRU.Remove(ce.elem)
	}
	f.cacheBytes -= ce.size
	if f.cacheBytes < 0 {
		f.cacheBytes = 0
	}
}

// clearCacheLocked resets the cache while preserving its capacity hint.
func (f *Fs) clearCacheLocked() {
	f.cache = make(map[string]*cacheEntry, len(f.cache))
	f.cacheLRU.Init()
	f.cacheBytes = 0
}

func (f *Fs) invalidateCache(remote string) {
	f.invalidateCacheAbs(f.absRemote(remote))
}

// invalidateAfterLocalMutation drops the cached state of absRemote after a
// mutation this process performed.
//
// In the dir layout the mutation went through mapApply, which updates the map
// state in place under the lock: the cached state already *is* the new truth, so
// dropping it only forces a full re-read (a remote GET plus a JSON decode) on the
// next stat of that directory - once per rename or delete, which is exactly the
// traffic metadata sidecars are meant to avoid. In the sparse layout a sidecar is
// a single small entry per path, so dropping it is cheap and keeps one code path.
func (f *Fs) invalidateAfterLocalMutation(absRemote string) {
	if f.dirMode {
		return
	}
	f.invalidateCacheAbs(absRemote)
}

// invalidateCacheAbs forgets everything cached about absRemote.
func (f *Fs) invalidateCacheAbs(absRemote string) {
	if f.dirMode {
		// The map of the entry's directory holds its attributes, and a directory
		// entry has a map of its own.
		f.mapDrop(f.mapDirOf(absRemote))
		f.mapDrop(absRemote)
		return
	}
	f.mu.Lock()
	f.removeCacheEntryLocked(absRemote)
	f.mu.Unlock()
}

func (f *Fs) invalidatePrefix(dir string) {
	prefix := f.absRemote(strings.TrimSuffix(dir, "/"))
	if f.dirMode {
		// Everything under prefix is gone or moved, including unflushed state.
		f.mapDiscardPrefix(prefix)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if prefix == "" {
		f.clearCacheLocked()
		return
	}
	for k := range f.cache {
		if k == prefix || strings.HasPrefix(k, prefix+"/") {
			f.removeCacheEntryLocked(k)
		}
	}
}

// invalidateSubtree drops cached resolutions for everything below dir, keeping
// dir's own entry. Owner changes only affect descendants, so this avoids
// throwing away the entry that was just written.
func (f *Fs) invalidateSubtree(dir string) {
	if f.dirMode {
		// Resolution walks the maps on every call, so nothing per-entry is cached
		// below dir; the map that changed was already updated in memory.
		return
	}
	prefix := f.absRemote(strings.TrimSuffix(dir, "/"))
	f.mu.Lock()
	defer f.mu.Unlock()
	if prefix == "" {
		// Nothing is "below" the base root without also being a child, so walk
		// the map and keep the base root entry itself.
		for k := range f.cache {
			if k != "" {
				f.removeCacheEntryLocked(k)
			}
		}
		return
	}
	for k := range f.cache {
		if strings.HasPrefix(k, prefix+"/") {
			f.removeCacheEntryLocked(k)
		}
	}
}

// cacheStatsSnapshot reports cache occupancy and effectiveness for the
// `cachestats` backend command so long-lived mounts can be monitored.
func (f *Fs) cacheStatsSnapshot() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	corruptMaps := 0
	dirtyMaps := 0
	for _, st := range f.maps {
		if st.corrupt != nil {
			corruptMaps++
		}
		if st.dirty() {
			dirtyMaps++
		}
	}
	return map[string]any{
		"layout":           f.opt.SidecarLayout,
		"entries":          len(f.cache),
		"bytes":            f.cacheBytes,
		"max_entries":      f.opt.CacheMaxEntries,
		"max_bytes":        int64(f.opt.CacheMaxSize),
		"maps":             len(f.maps),
		"maps_bytes":       f.mapBytes,
		"corrupt_maps":     corruptMaps,
		"corrupt_sidecars": f.corruptSidecars,
		"dirty_maps":       dirtyMaps,
		"hits":             f.cacheStat.hits,
		"misses":           f.cacheStat.misses,
		"evictions":        f.cacheStat.evictions,
		"ttl":              time.Duration(f.opt.CacheTTL).String(),
		"pending_writes":   len(f.pending),
		"inflight_writes":  len(f.inflight),
		"written":          f.writeStat.written,
		"failed_writes":    f.writeStat.failed,
		"retried_writes":   f.writeStat.retried,
		"overflow_writes":  f.writeStat.overflow,
		"last_write_error": errString(f.writeStat.lastErr),
	}
}

// errString renders an error for the cachestats report.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
