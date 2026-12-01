// Debounced, ordered and durable sidecar writeback: queueing, the worker pool,
// retries, quiescing and the persistence primitives themselves.
package posixmeta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
)

// scheduleSidecarUpdate queues (or, when writeback_delay is zero, applies) a
// sidecar update. The cache is updated immediately so readers never observe
// stale metadata while the write is still debounced.
//
// The returned error is only non-nil for the synchronous paths; queued updates
// are retried in the background until they succeed, so they are never silently
// dropped.
// persistSidecarNow persists a sidecar on the synchronous path.
//
// The optimistic cache entry was installed by scheduleSidecarUpdate so a stat
// immediately after `chmod` reports the new value. Nothing retries on this path,
// so a failed write must drop that entry instead of leaving a value cached that
// is not on the remote: the next read would report metadata that a remount (or
// another client) will not see.
func (f *Fs) persistSidecarNow(ctx context.Context, absRemote string, sc *sidecarData) error {
	if err := f.persistSidecarAbs(ctx, absRemote, sc); err != nil {
		f.invalidateCacheAbs(absRemote)
		return err
	}
	return nil
}

// scheduleSidecarUpdate queues (or, without debouncing, persists) the sidecar of
// remote.
func (f *Fs) scheduleSidecarUpdate(ctx context.Context, remote string, sc *sidecarData) error {
	if f.dirMode {
		return f.scheduleDirUpdate(ctx, remote, sc)
	}
	absRemote := f.absRemote(remote)
	f.putCache(absRemote, sc)

	delay := time.Duration(f.opt.WritebackDelay)
	if delay <= 0 || f.opt.WritebackWorkers <= 0 || f.isStopped() {
		f.quiesceAbs(ctx, absRemote)
		return f.persistSidecarNow(ctx, absRemote, sc)
	}

	f.startWriteback()

	f.mu.Lock()
	if f.stopped {
		f.mu.Unlock()
		f.quiesceAbs(ctx, absRemote)
		return f.persistSidecarNow(ctx, absRemote, sc)
	}
	// Keeping the debounce queue bounded matters on a mount that touches more
	// entries than expected: persist synchronously rather than grow without
	// limit. Nothing is lost, only coalesced less.
	if f.opt.PendingMaxEntries > 0 && len(f.pending) >= f.opt.PendingMaxEntries {
		if _, queued := f.pending[absRemote]; !queued {
			f.writeStat.overflow++
			f.mu.Unlock()
			f.quiesceAbs(ctx, absRemote)
			return f.persistSidecarNow(ctx, absRemote, sc)
		}
	}

	f.writeGen++
	gen := f.writeGen
	pw, queued := f.pending[absRemote]
	if !queued {
		pw = &pendingWrite{}
		f.pending[absRemote] = pw
	}
	if pw.timer != nil {
		pw.timer.Stop()
	}
	pw.data = cloneSidecar(sc)
	pw.gen = gen
	pw.fails = 0
	pw.due = time.Now().Add(delay)
	pw.timer = time.AfterFunc(delay, func() { f.enqueueWrite(absRemote) })
	f.mu.Unlock()
	return nil
}

// startWriteback lazily starts the writeback worker pool.
func (f *Fs) startWriteback() {
	f.startOnce.Do(func() {
		for i := 0; i < f.opt.WritebackWorkers; i++ {
			f.workers.Add(1)
			go f.writebackWorker()
		}
	})
}

// stopWriteback stops the worker pool. Pending updates must be flushed first.
func (f *Fs) stopWriteback() {
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	f.stopOnce.Do(func() { close(f.stopCh) })
	f.workers.Wait()
}

// isStopped reports whether the writeback engine has been shut down.
func (f *Fs) isStopped() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped
}

// enqueueWrite hands a due path to the worker pool, blocking briefly when the
// queue is full so a burst of debounced updates cannot be dropped. It returns
// immediately once the engine is stopped; Shutdown has already flushed by then.
func (f *Fs) enqueueWrite(absRemote string) {
	select {
	case f.ready <- absRemote:
	case <-f.stopCh:
	}
}

func (f *Fs) writebackWorker() {
	defer f.workers.Done()
	for {
		select {
		case absRemote := <-f.ready:
			f.writebackOnce(absRemote)
		case <-f.stopCh:
			return
		}
	}
}

// writebackOnce persists the current pending update for absRemote.
func (f *Fs) writebackOnce(absRemote string) {
	f.mu.Lock()
	pw, ok := f.pending[absRemote]
	if !ok {
		f.mu.Unlock()
		return
	}
	if _, busy := f.inflight[absRemote]; busy {
		// The in-flight write reschedules a superseding generation when it
		// finishes, so there is nothing to do here.
		f.mu.Unlock()
		return
	}
	gen := pw.gen
	data := cloneSidecar(pw.data)
	pw.timer = nil
	f.inflight[absRemote] = gen
	f.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), writebackTimeout)
	var err error
	if f.dirMode {
		err = f.mapWrite(ctx, absRemote) // absRemote is the map directory in this layout
	} else {
		err = f.persistSidecarAbs(ctx, absRemote, data)
	}
	cancel()
	f.finishWriteback(ctx, absRemote, gen, err)
}

// finishWriteback releases the in-flight marker and either drops the pending
// update (success, still current), reschedules it (success, superseded by a
// newer generation) or retries it with exponential backoff.
func (f *Fs) finishWriteback(ctx context.Context, absRemote string, gen uint64, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.inflight, absRemote)
	pw := f.pending[absRemote]

	if err == nil {
		f.writeStat.written++
		if pw == nil || pw.gen == gen {
			delete(f.pending, absRemote)
		} else {
			// A newer update arrived while this one was being written.
			f.armRetryLocked(absRemote, pw, 0)
		}
		f.notifyLocked()
		return
	}

	f.writeStat.failed++
	f.writeStat.lastErr = err
	if pw == nil {
		f.notifyLocked()
		return
	}
	pw.fails++
	f.writeStat.retried++
	backoff := f.retryBackoff(pw.fails)
	f.armRetryLocked(absRemote, pw, backoff)
	f.notifyLocked()
	fs.CountError(ctx, err)
	fs.Errorf(f, "posixmeta: sidecar writeback failed for %q (attempt %d, retrying in %v): %v", absRemote, pw.fails, backoff, err)
}

// retryBackoff returns the exponential backoff before retry number n.
func (f *Fs) retryBackoff(n int) time.Duration {
	maxDelay := time.Duration(f.opt.WritebackRetryMax)
	if maxDelay <= 0 {
		maxDelay = 5 * time.Minute
	}
	delay := time.Second
	for i := 1; i < n && delay < maxDelay; i++ {
		delay *= 2
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	return delay
}

// armRetryLocked (re)arms the timer that enqueues a pending update.
func (f *Fs) armRetryLocked(absRemote string, pw *pendingWrite, delay time.Duration) {
	if pw.timer != nil {
		pw.timer.Stop()
	}
	pw.due = time.Now().Add(delay)
	pw.timer = time.AfterFunc(delay, func() { f.enqueueWrite(absRemote) })
}

// notifyLocked wakes goroutines waiting in flushPendingAbs.
func (f *Fs) notifyLocked() {
	close(f.notify)
	f.notify = make(chan struct{})
}

// flushPending synchronously persists any debounced update for remote.
func (f *Fs) flushPending(ctx context.Context, remote string) error {
	return f.flushPendingAbs(ctx, f.writeUnit(f.absRemote(remote)))
}

// flushPendingAbs synchronously persists the pending update for absRemote,
// waiting for an in-flight writeback of the same path first so updates are
// applied in order. Failures leave the update queued for retry.
func (f *Fs) flushPendingAbs(ctx context.Context, absRemote string) error {
	if f.dirMode {
		for {
			st, err := f.mapStateFor(ctx, absRemote)
			if err != nil {
				return err
			}
			f.mu.Lock()
			dirty := st.dirty()
			f.mu.Unlock()
			if !dirty {
				f.cancelPendingAbs(absRemote)
				return nil
			}
			if err := f.waitInflight(ctx, absRemote); err != nil {
				return err
			}
			if err := f.mapWrite(ctx, absRemote); err != nil {
				return err
			}
		}
	}
	for {
		f.mu.Lock()
		pw, queued := f.pending[absRemote]
		if !queued {
			f.mu.Unlock()
			return nil
		}
		if _, busy := f.inflight[absRemote]; busy {
			waiter := f.notify
			f.mu.Unlock()
			select {
			case <-waiter:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if pw.timer != nil {
			pw.timer.Stop()
			pw.timer = nil
		}
		gen := pw.gen
		data := cloneSidecar(pw.data)
		f.inflight[absRemote] = gen
		f.mu.Unlock()

		err := f.persistSidecarAbs(ctx, absRemote, data)
		f.finishWriteback(ctx, absRemote, gen, err)
		if err != nil {
			return err
		}
	}
}

// runParallel calls fn for every item with at most workers calls in flight and
// returns the first error, ctx.Err() included.
//
// Every goroutine releases exactly the worker slot it acquired: once ctx is
// done no further item is scheduled and the call returns when the running ones
// finish. This helper exists because the hand-rolled copies of this pattern
// released a slot on the ctx.Done() branch that was never acquired, which
// deadlocked the flush (and therefore the atexit handler) on a cancelled
// context.
func runParallel(ctx context.Context, items []string, workers int, fn func(context.Context, string) error) error {
	if len(items) == 0 {
		return nil
	}
	if workers < 1 {
		workers = 1
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	setErr := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	sem := make(chan struct{}, workers)
	for _, item := range items {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			setErr(ctx.Err())
			wg.Wait()
			return firstErr
		}
		wg.Add(1)
		go func(item string) {
			defer wg.Done()
			defer func() { <-sem }()
			setErr(fn(ctx, item))
		}(item)
	}
	wg.Wait()
	return firstErr
}

// flushAllPending persists every queued update. It is used by CleanUp and
// Shutdown, and by tests; updates that fail stay queued for the retry loop.
func (f *Fs) flushAllPending(ctx context.Context) error {
	if f.dirMode {
		return f.flushAllMaps(ctx)
	}
	f.mu.Lock()
	remotes := make([]string, 0, len(f.pending))
	for r := range f.pending {
		remotes = append(remotes, r)
	}
	failedBefore := f.writeStat.failed
	f.mu.Unlock()

	firstErr := runParallel(ctx, remotes, f.opt.WritebackWorkers, f.flushPendingAbs)

	if firstErr == nil {
		f.mu.Lock()
		if f.writeStat.failed > failedBefore {
			firstErr = f.writeStat.lastErr
		}
		f.mu.Unlock()
	}
	return firstErr
}

// flushPrefixPending flushes pending updates for dir and everything below it.
//
// A pending update is keyed by its write unit: the entry path in the sparse
// layout, the directory map in the dir layout, so the units of a subtree are
// selected by prefix. The dir layout has one exception: a directory's own
// attributes are stored in the map of its *parent*, which lies outside the
// prefix, so that unit is flushed explicitly. DirMove relies on this to persist
// the source tree before it moves, and the moved directory's own entry is part
// of it.
func (f *Fs) flushPrefixPending(ctx context.Context, dir string) error {
	prefix := f.absRemote(strings.TrimSuffix(dir, "/"))
	f.mu.Lock()
	var remotes []string
	for r := range f.pending {
		if prefix == "" || r == prefix || strings.HasPrefix(r, prefix+"/") {
			remotes = append(remotes, r)
		}
	}
	if f.dirMode {
		parent := f.mapDirOf(prefix)
		queued := false
		for _, r := range remotes {
			if r == parent {
				queued = true
				break
			}
		}
		if !queued {
			remotes = append(remotes, parent)
		}
	}
	f.mu.Unlock()

	return runParallel(ctx, remotes, f.opt.WritebackWorkers, f.flushPendingAbs)
}

// cancelPendingAbs drops a queued update without writing it, for cases where the
// entry itself is being replaced or deleted. Pending is the source of truth for
// unflushed metadata, so this must only be used when the update is obsolete.
func (f *Fs) cancelPendingAbs(absRemote string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pw, ok := f.pending[absRemote]; ok {
		if pw.timer != nil {
			pw.timer.Stop()
		}
		delete(f.pending, absRemote)
	}
}

// waitInflight waits until no writeback for absRemote is in progress.
func (f *Fs) waitInflight(ctx context.Context, absRemote string) error {
	for {
		f.mu.Lock()
		if _, busy := f.inflight[absRemote]; !busy {
			f.mu.Unlock()
			return nil
		}
		waiter := f.notify
		f.mu.Unlock()
		select {
		case <-waiter:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// quiesceAbs cancels queued updates for absRemote and waits for an in-flight
// writeback of it, so a following move or delete cannot race a stale write that
// would resurrect or overwrite the sidecar.
func (f *Fs) quiesceAbs(ctx context.Context, absRemote string) {
	absRemote = f.writeUnit(absRemote)
	f.cancelPendingAbs(absRemote)
	if err := f.waitInflight(ctx, absRemote); err != nil {
		fs.Debugf(f, "posixmeta: writeback for %q still in flight: %v", absRemote, err)
	}
}

// quiescePrefix is quiesceAbs for dir and everything below it.
func (f *Fs) quiescePrefix(ctx context.Context, dir string) {
	prefix := f.absRemote(strings.TrimSuffix(dir, "/"))
	f.cancelPendingPrefix(dir)

	f.mu.Lock()
	var busy []string
	for r := range f.inflight {
		if prefix == "" || r == prefix || strings.HasPrefix(r, prefix+"/") {
			busy = append(busy, r)
		}
	}
	f.mu.Unlock()

	for _, r := range busy {
		if err := f.waitInflight(ctx, r); err != nil {
			fs.Debugf(f, "posixmeta: writeback for %q still in flight: %v", r, err)
			return
		}
	}
}

// cancelPendingPrefix drops queued updates for dir and everything below it.
func (f *Fs) cancelPendingPrefix(dir string) {
	prefix := f.absRemote(strings.TrimSuffix(dir, "/"))
	f.mu.Lock()
	defer f.mu.Unlock()
	for r, pw := range f.pending {
		if prefix == "" || r == prefix || strings.HasPrefix(r, prefix+"/") {
			if pw.timer != nil {
				pw.timer.Stop()
			}
			delete(f.pending, r)
		}
	}
}

// persistSidecarAbs writes (or deletes) the sidecar for an absolute path.
func (f *Fs) persistSidecarAbs(ctx context.Context, absRemote string, sc *sidecarData) error {
	if f.dirMode {
		changed, err := f.mapApply(ctx, absRemote, sc, time.Now())
		if err != nil || !changed {
			return err
		}
		return f.mapWrite(ctx, f.mapDirOf(absRemote))
	}
	if sc == nil {
		return f.deleteSidecarAbsImmediate(ctx, absRemote)
	}
	scPath := f.sidecarRemote(absRemote)

	payload, err := json.Marshal(sc)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	info := object.NewStaticObjectInfo(
		scPath,
		time.Now().UTC(),
		int64(len(payload)),
		true,
		nil,
		f.base,
	)
	_, err = f.base.Put(ctx, bytes.NewReader(payload), info)
	return err
}

func (f *Fs) deleteSidecarImmediate(ctx context.Context, remote string) error {
	return f.deleteSidecarAbsImmediate(ctx, f.absRemote(remote))
}

func (f *Fs) deleteSidecarAbsImmediate(ctx context.Context, absRemote string) error {
	if f.dirMode {
		changed, err := f.mapApply(ctx, absRemote, nil, time.Time{})
		if err != nil || !changed {
			return err
		}
		return f.mapWrite(ctx, f.mapDirOf(absRemote))
	}
	f.invalidateCacheAbs(absRemote)
	scPath := f.sidecarRemote(absRemote)
	scObj, err := f.base.NewObject(ctx, scPath)
	if err != nil {
		if errors.Is(err, fs.ErrorObjectNotFound) {
			return nil
		}
		return err
	}
	return scObj.Remove(ctx)
}
