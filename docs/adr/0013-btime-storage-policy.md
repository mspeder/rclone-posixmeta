# ADR 0013 — btime storage policy (`store_btime`, no zero-value btime)

## Status

Accepted (2026-11-30).

## Context

`posixmeta` persists `btime` from the metadata a write carries (`backend
setmeta`, `rclone copy --metadata`, `MkdirMetadata`). rclone backends report
`btime` unconditionally in some cases even when the underlying filesystem has
none: the `local` backend formats `statx`'s `stx_btime` as
`time.Unix(0, 0).Format(...)`, so an unsupported birth time arrives as
`1970-01-01T00:00:00Z`.

That value carries no information, yet it wrote a sidecar (or a directory-map
key) for every entry of a `rclone copy --metadata` run — exactly the write churn
the backend avoids for `atime`/`ctime` — and it was reported by
`lsjson --metadata`. Separately, many trees never consume `btime` at all, so a
way to disable it entirely is useful.

## Decision

1. **A zero-value btime is `absent`.** `zeroBTime(t)` is true for Go's zero time
   and for the Unix epoch (instant comparison, so any zone offset of
   `1970-01-01T00:00:00Z` counts).
   * `applyPOSIXAttrs` normalises it to "not set": an explicit epoch clears a
     previous btime instead of recording one.
   * `buildSparseSidecar` never emits it (this covers both `sidecar_layout`
     values, since the `dir` layout derives its map keys from that function).
   * `resolve` ignores a stored zero btime, so a legacy sidecar written before
     this rule is not reported and is dropped by the entry's next metadata
     write. Nothing rewrites objects on read.
2. **New option `store_btime` (default `true`).** When false, no write path
   stores a btime (`setmeta`, `Put`/`afterPut`, `MkdirMetadata`, `chmod`/
   `chown`, `pinChildAttrs`, proxied-link sidecars). It is a *write* policy:
   an already-stored btime is still reported until an update rewrites the entry
   without it, so turning the option on/off does not hide data that is on disk.

No schema change: old sidecars/maps parse as before, and the absence of the
field is already `omitempty`.

## Consequences

* `rclone copy --metadata` from a filesystem without btime support writes no
  btime and no btime-only sidecar.
* `store_btime = false` gives a tree the metadata it actually uses (mode, uid,
  gid, symlink) with fewer fields and no risk of btime churn.
* A real `btime` set to the exact epoch cannot be stored; it is
  indistinguishable from "unknown", which is the intended trade-off.
* Wrapped-backend metadata is still passed through: `Metadata()` may show the
  wrapped backend's own `btime` (e.g. a `local` remote over a filesystem that
  supports it). `store_btime` governs the `posixmeta` sidecar, not the wrapped
  remote.

Covered by `TestBuildSparseSidecarNeverStoresZeroBTime`,
`TestBuildSparseSidecarStoreBTimeDisabled`,
`TestSetMetadataNeverStoresZeroBTime`, `TestSetMetadataStoreBTimeDisabled`,
`TestDirLayoutBTimeStoragePolicy`, `test_cli_zero_btime_is_not_stored`,
`test_cli_store_btime_disabled` and `test_cli_dir_layout_btime_policy`.
