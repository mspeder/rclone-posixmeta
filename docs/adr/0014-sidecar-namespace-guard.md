# ADR 0014 — the sidecar namespace is backend-owned (`hide_sidecars` is display only)

## Status

Accepted (2026-12-01).

## Context

`posixmeta` stores its metadata in objects that share the namespace of user data:
`<dir>.<prefix>.<entry>` per-entry sidecars in the `sparse` layout, the bare
`<dir>.<prefix>` directory map plus `<prefix>.tmp.*` staging objects and
`<prefix>.corrupt.*` quarantines in the `dir` layout. `Put` therefore refuses to
write to those names.

That guard was conditional on `hide_sidecars`, the option that controls whether
existing sidecars show up in `List`/`NewObject`. The two concerns were conflated:

* `hide_sidecars` is a **display** policy. A user may reasonably want to see the
  sidecars of a remote they inspect with `rclone lsf` (e.g. to audit them, or to
  clean up after an older layout).
* Rejecting payload writes to the reserved names is an **integrity** control. A
  payload accepted at `.posixmeta.x` is not user data: the next metadata read
  parses it as `x`'s sidecar. Anyone able to write through the remote (any
  `--allow-other` mount user, any `rclone copy` client, any process sharing the
  credentials) could therefore set an arbitrary `mode`/`uid`/`gid`/`symlink` on
  an entry they do not own — a privilege escalation on the FUSE mount, and
  silently wrong metadata everywhere else.

In the `dir` layout the same hole was worse: a forged document at `<dir>.<prefix>`
is the whole directory's metadata, including the layout declaration for the root.

## Decision

1. **`Put` rejects the reserved namespace unconditionally** (`isSidecar`, which
   covers `<prefix>`, `<prefix>.<entry>`, `<prefix>.tmp.*` and
   `<prefix>.corrupt.*`). The check no longer depends on any option.
   `hide_sidecars` keeps its meaning: it decides whether existing sidecars are
   listed and whether `NewObject` on a sidecar path reports
   `fs.ErrorObjectNotFound`.
2. **`backend setmeta` no longer treats every `NewObject` failure as "this is a
   directory"**: only `fs.ErrorObjectNotFound`/`fs.ErrorIsDir` fall through to
   the directory path, and any other error is returned. Silently attributing a
   transient/permission failure to a directory would write metadata into the
   wrong object.
3. **The prefix itself is validated at startup** (`validateSidecarPrefix`):
   empty is replaced by the default, but `.`, `..`, anything containing `/` or
   NUL, and values with leading/trailing whitespace are rejected. The prefix ends
   up as a real object name, and a value that is not a single plain path
   component would make the reserved names ambiguous or resolve outside the
   directory they belong to.

## Consequences

* Trust model, now explicit: **whoever can write to the wrapped remote can write
  sidecars with `backend setmeta`, `rclone copy --metadata` or a direct backend
  client.** The guard prevents accidental and mount-mediated forgery, not a
  hostile client with the remote's credentials. Such a client must be kept out
  of the remote at the infrastructure level; on a shared `--allow-other` mount,
  `--metadata-permissions` (on by default with `--metadata-push`) is what keeps
  one mount user out of another's entries.
* `hide_sidecars = false` remains a read-only convenience; it can no longer be
  used to upload sidecars directly. Writing metadata is done through
  `Put`+metadata, `MkdirMetadata`, `backend setmeta` or `chmod`/`chown` through a
  `--metadata-push` mount, all of which validate the values.
* A `rclone` tree that legitimately contains a file named like a sidecar (for
  example a literal `.posixmeta.notes.txt`, or a `*.rclonelink` under
  `proxy_links = false` while a sidecar exists) cannot be uploaded with the
  backend in that layout; use a different `sidecar_prefix` for such trees.
* No schema change; both layouts are covered by the same guard.
