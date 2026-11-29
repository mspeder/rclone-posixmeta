# ADR 0012 — Optional parent-directory mode inheritance (`inherit_parent_mode`)

## Status

Accepted (2026-11-29).

## Context

An entry without a sidecar override resolves to `default_file_mode` (files) or
`default_dir_mode` (directories). That is one flat value per entry kind
(ADR 0011 keeps them as the `rclone copy`/pre-existing-tree baseline and as the
sparseness threshold), so a tree cannot say "everything below this directory has
this directory's permissions" without a sidecar per entry:

```bash
chmod 0750 /mnt/pm/proj      # records 0750 for proj only
stat -c '%a' /mnt/pm/proj/f  # still 0644 (default_file_mode)
```

`inherit_parent_owner` already solves exactly this problem for `uid`/`gid`.
`inherit_parent_mode` is the mode counterpart, opt-in and off by default so a
mode reported by an existing mount cannot change silently.

## Decision

New option `inherit_parent_mode` (default `false`), available in both
`sidecar_layout` values — it needs no schema or on-disk change, because
`resolve()` and `buildSparseSidecar()` already read sidecars through
`getSidecarAbs()` (a sparse `<prefix>.<name>` object or the entry's key in its
parent's directory map).

For an entry **without its own recorded mode**:

* **Directory** → the mode of the nearest ancestor directory that records one,
  **verbatim**, setuid/setgid/sticky included (`02755` → `02755`).
* **Regular file** → that same ancestor mode **masked with `0666`**, i.e. with
  the execute *and* special bits removed (`0755` → `0644`, `02755` → `0644`).
  A default `umask 022` `touch` under a `0755` directory therefore still writes
  no sidecar.
* **Chain base** → `default_dir_mode` (the root's own default). A file directly
  under the remote root is therefore `default_dir_mode & 0666`
  (`0755` → `0644`), and **`default_file_mode` is never consulted while the
  option is on**. It is still parsed and validated (so a config keeps working
  when the flag is toggled) and still applies when the flag is off.
* An entry's **own recorded mode always wins**. It is also the sparseness
  baseline: an entry whose mode equals the inherited value stores nothing, and
  reverting a `chmod` to the inherited value deletes its sidecar again.
* The walk is the same ancestor set as `inheritedOwner`: base-relative
  `absRemote` (so a subpath filesystem such as `pm:dir` inherits from within
  itself), nearest first, stopping at the `Fs` root. An ancestor whose sidecar
  cannot be read or parsed is counted, logged and skipped rather than failing
  the `stat`.

### Inheritance is a snapshot, not a live policy

A live reading of the paragraph above — every `stat` re-resolves the ancestors —
means a directory `chmod` silently rewrites the mode of everything below it that
has no sidecar. A local filesystem does not do that: `chmod dir` changes `dir`,
and only `chmod -R` touches its content. Since posixmeta presents itself as a
POSIX filesystem, the write side follows the filesystem:

* When a directory's own `mode` (or, with `inherit_parent_owner`, its `uid`/
  `gid`) changes through `SetMetadata`/`chmod`/`chown`/`backend setmeta`,
  `pinChildAttrs()` lists its **direct children** and records the value each of
  them resolved to *before* the change (`old` in `posixmeta.go`), for the
  attributes the child does not record itself.
* The frozen value is written as an ordinary override (sparse `<prefix>.<name>`
  sidecar, or the child's key in the directory map), so the child keeps it and
  the new directory mode only becomes the default for entries created afterwards.
* Only **one level** is needed: a pinned child directory is the new baseline for
  its own subtree, so grandchildren do not need a write of their own.
* `pinChildAttrs` starts from the child's own `resolve()` result and only
  replaces the inherited fields, so a recorded `uid`/`gid`, `btime` or proxied
  `symlink` target in the same sidecar is never dropped. Link entries are
  skipped (their mode comes from `--link-perms`).
* The same pass keeps the tree sparse: when the change moves the baseline onto
  the values a child records itself, that override no longer says anything and
  is **deleted** (the sidecar object, or the child's key in the directory map)
  instead of lingering as an entry that overrides nothing. A sidecar that keeps
  another attribute (`btime`, a `uid`/`gid`, a proxied `symlink`) is rewritten
  without the redundant field. Nothing is written when the pin and that cleanup
  leave the stored sidecar unchanged.
* Failures are counted and logged, never returned: the directory's own update
  already succeeded and queued sidecar writes are retried in the background.

`rclone copy`/`sync` writes, entries created before the change and anything
whose mode/owner equals the new value are unaffected.

## Consequences

* A directory `chmod` is local, like on ext4: existing content keeps its mode, so
  a `chmod` can never silently change permissions the user did not name. The
  subtree default applies to entries created afterwards.
* Retargeting an existing tree is explicit (`chmod -R`, `chown -R`, or a
  `backend setmeta` per entry) and therefore costs a write per entry — the
  trade-off for not rewriting a tree behind the user's back.
* Because the freeze is written through the normal sparseness rules, a child
  whose frozen value equals the **new** directory value needs no entry at all
  and keeps following the parent afterwards. This is indistinguishable at that
  moment (the values are equal) and is recorded as a residual below. The same
  rule removes an override that the change made redundant, so a directory
  `chmod` never leaves behind a sidecar that overrides nothing.
* Cost of a directory `chmod`/`chown`: one direct `List` plus, in `sparse`
  layout, one sidecar object per child whose value would otherwise change; with
  `sidecar_layout = dir` all of them land in the directory's own map, i.e. one
  object write for the whole directory. That is why the aggregate layout is the
  recommended one for trees that are routinely `chmod`/`chown`ed.
* A mount performs that listing inside the `setattr` call, so the `chmod`
  syscall can block for the duration of a remote listing on a huge directory.
* Entries created through a `--metadata-push` mount are unaffected in kind: the
  kernel-provided mode is stamped, so it survives later parent changes and only
  stays sparse while it happens to equal the inherited value. Under a parent
  whose mode is not the umask-derived default (`0777`, `0770`, `2750`, …) a
  create therefore records its mode; that is correct — the file really is
  `0644`, not the inherited `0666`.
* `default_file_mode` becomes unused in this mode. That is deliberate: a flat
  file default would break the transitivity the option exists for. Configs
  generated by older releases keep working unchanged in both modes.
* Cost of resolving an entry that has no mode of its own: one ancestor sidecar
  lookup, exactly like the owner inheritance that is already enabled by default;
  all of those reads go through the same TTL/LRU sidecar cache and the listing
  priming, so a `stat` storm after `ls` stays cheap.
* A directory `chmod` also invalidates the cached subtree resolutions when the
  option is on (it already did for `uid`/`gid`), so the pinned values are
  visible immediately instead of after `cache_ttl`.

## Alternatives considered

* **Live inheritance (just re-resolve the ancestors on every access).** This is
  what the option first did, and it makes `chmod dir` a silent subtree-wide
  rewrite that diverges from every local filesystem (and from the `chmod` the
  user actually issued). Rejected; the read path is still lazy, the write path
  now pins. `install -d`-style workflows that relied on it must use
  `chmod -R`/`chown -R`.
* **Recursive pin of the whole subtree.** One level is provably sufficient
  (a pinned child is the baseline for its own children), so a recursive walk
  would only add O(subtree) reads and writes.
* **Always inherit the immediate parent's *resolved* mode recursively** (root
  base `default_dir_mode`). Equivalent for directories, but it makes
  `default_file_mode` dead by construction and needs recursion with a depth
  guard; walking the ancestors for the nearest recorded mode yields the same
  values without recursion (an unrecorded directory passes its parent's value
  through).
* **Strip nothing (files inherit the parent mode too).** Rejected by the
  requirement: a `0755` directory would then make every `0644` file differ from
  its default, so a default-umask `touch`/`cp` would write a sidecar per file
  and the mode reported for existing trees would change.
* **Apply the execute bits to files (`parent & 0777`).** Same problem, plus it
  makes every `rclone copy` of a plain file executable.

## Residuals

* A child frozen at exactly the new directory value is not written at all
  (sparseness invariant), so it follows a *subsequent* parent change again. A
  "pinned" marker would need a schema change; the values are identical at the
  moment of the freeze, so this is not observable until the parent changes
  again. Conversely, an override that the change made equal to the inherited
  value is deleted rather than kept as a no-op, so it is not pinned either.
* The `chmod`/`chown` cost is proportional to the direct child count of the
  changed directory (`sparse`: one object each). A `chmod -R` therefore costs
  the same order as a local `chmod -R`.
* The walk uses the same base-relative ancestor set as `inherit_parent_owner`
  (so a subpath root's own recorded mode counts); the filesystem root entry
  itself never inherits from above it.
* Metadata changed by another process is still invisible to a mount until its
  sidecar cache expires (`cache_ttl`), inherited modes included.
