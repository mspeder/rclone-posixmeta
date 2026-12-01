package posixmeta

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
)

// dirLayoutFs builds a posixmeta Fs using the per-directory map layout.
func dirLayoutFs(t *testing.T, extra map[string]string) (*Fs, string) {
	t.Helper()
	rawDir := t.TempDir()
	if extra == nil {
		extra = map[string]string{}
	}
	extra["sidecar_layout"] = layoutDir
	return newTestFs(t, rawDir, extra), rawDir
}

// putFileForTest uploads a regular file through the Fs.
func putFileForTest(t *testing.T, f *Fs, remote, content string) fs.Object {
	t.Helper()
	src := object.NewStaticObjectInfo(remote, time.Now(), int64(len(content)), true, nil, f.wrapped)
	obj, err := f.Put(context.Background(), strings.NewReader(content), src)
	if err != nil {
		t.Fatalf("Put(%q): %v", remote, err)
	}
	return obj
}

// setmetaForTest applies POSIX metadata through the backend command, which
// flushes synchronously.
func setmetaForTest(t *testing.T, f *Fs, target string, kv ...string) {
	t.Helper()
	opt := make(map[string]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		opt[kv[i]] = kv[i+1]
	}
	if _, err := f.Command(context.Background(), "setmeta", []string{target}, opt); err != nil {
		t.Fatalf("setmeta %q %v: %v", target, opt, err)
	}
}

// readMapDoc parses the map document of dir, failing if it does not exist.
func readMapDoc(t *testing.T, rawDir, dir string) sidecarMap {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join(rawDir, dir, defaultSidecarPrefix))
	if err != nil {
		t.Fatalf("read map of %q: %v", dir, err)
	}
	var doc sidecarMap
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("parse map of %q: %v", dir, err)
	}
	return doc
}

// mapFiles lists every metadata object under root, relative to root.
func mapFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		base := filepath.Base(path)
		if base == defaultSidecarPrefix || strings.HasPrefix(base, defaultSidecarPrefix+".") {
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %q: %v", root, err)
	}
	return out
}

func mapKeys(doc sidecarMap) []string {
	keys := make([]string, 0, len(doc.Entries))
	for k := range doc.Entries {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}

func sortStrings(in []string) {
	sort.Strings(in)
}

func requireKeys(t *testing.T, doc sidecarMap, want ...string) {
	t.Helper()
	got := mapKeys(doc)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("map keys = %v, want %v", got, want)
	}
}

func metadataForTest(t *testing.T, f *Fs, remote string) fs.Metadata {
	t.Helper()
	obj, err := f.NewObject(context.Background(), remote)
	if err != nil {
		t.Fatalf("NewObject(%q): %v", remote, err)
	}
	meta, err := obj.(fs.Metadataer).Metadata(context.Background())
	if err != nil {
		t.Fatalf("Metadata(%q): %v", remote, err)
	}
	return meta
}

func TestDirLayoutStoresOneMapPerDirectory(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	putFileForTest(t, f, "a.txt", "a")
	setmetaForTest(t, f, "a.txt", "mode", "0700")
	// The directory gains its owner before its child exists, so the child is a
	// sparse entry that inherits it (a later chown would freeze the child).
	setmetaForTest(t, f, "dir", "uid", "2001", "gid", "2002")
	putFileForTest(t, f, "dir/b.txt", "b")
	setmetaForTest(t, f, "dir/b.txt", "mode", "0600")

	rootDoc := readMapDoc(t, rawDir, "")
	if rootDoc.Version != mapSchemaVersion {
		t.Fatalf("root map = %+v, want schema v%d", rootDoc, mapSchemaVersion)
	}
	requireKeys(t, rootDoc, "a.txt", "dir")
	if got := rootDoc.Entries["a.txt"].Mode; got != "0700" {
		t.Fatalf("a.txt mode = %q, want 0700", got)
	}
	if uid := rootDoc.Entries["dir"].UID; uid == nil || *uid != 2001 {
		t.Fatalf("dir uid = %v, want 2001", uid)
	}
	requireKeys(t, readMapDoc(t, rawDir, "dir"), "b.txt")

	// One aggregate object per directory and no per-entry sidecars.
	for _, name := range mapFiles(t, rawDir) {
		if strings.HasPrefix(filepath.Base(name), defaultSidecarPrefix+".") {
			t.Fatalf("unexpected per-entry sidecar %q", name)
		}
	}

	entries, err := f.List(ctx, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("List returned %d entries, want 2 (map must be hidden)", len(entries))
	}
	if meta := metadataForTest(t, f, "a.txt"); meta["mode"] != "0700" {
		t.Fatalf("a.txt metadata = %v", meta)
	}
	child := metadataForTest(t, f, "dir/b.txt")
	if child["mode"] != "0600" || child["uid"] != "2001" || child["gid"] != "2002" {
		t.Fatalf("dir/b.txt metadata = %v, want mode 0600 uid 2001 gid 2002", child)
	}
}

// The map header is minimal: the schema version is the sole layout
// discriminator (no "layout" tag) and the checksum is bare lowercase hex.
func TestDirLayoutDocumentHeaderIsMinimal(t *testing.T) {
	f, rawDir := dirLayoutFs(t, nil)
	putFileForTest(t, f, "a.txt", "a")
	setmetaForTest(t, f, "a.txt", "mode", "0700")

	payload, err := os.ReadFile(filepath.Join(rawDir, defaultSidecarPrefix))
	if err != nil {
		t.Fatalf("read map: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatalf("parse map: %v", err)
	}
	if len(fields) != 3 {
		t.Fatalf("map header keys = %v, want exactly v, crc, entries", fields)
	}
	for _, key := range []string{"v", "crc", "entries"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("map header is missing %q: %s", key, payload)
		}
	}
	if _, ok := fields["layout"]; ok {
		t.Fatalf("map header still carries a layout tag: %s", payload)
	}
	var crc string
	if err := json.Unmarshal(fields["crc"], &crc); err != nil {
		t.Fatalf("parse crc: %v", err)
	}
	if len(crc) != 8 {
		t.Fatalf("crc = %q, want 8 bare hex digits", crc)
	}
	if _, err := hex.DecodeString(crc); err != nil {
		t.Fatalf("crc %q is not hex: %v", crc, err)
	}
}

// The retired "layout" tag is ignored by the decoder, but the checksum is bare
// hex only: a legacy "crc32:" prefix is a mismatch, so such a document is
// corrupt and must be repaired.
func TestDirLayoutRetiredHeaderFields(t *testing.T) {
	const entries = `{"a.txt":{"mode":"0700"}}`
	sum := fmt.Sprintf("%08x", crc32.ChecksumIEEE([]byte(entries)))

	if _, err := decodeMap([]byte(`{"v":2,"crc":"` + sum + `","entries":` + entries + `}`)); err != nil {
		t.Fatalf("bare header rejected: %v", err)
	}
	if _, err := decodeMap([]byte(`{"v":2,"layout":"dir","crc":"` + sum + `","entries":` + entries + `}`)); err != nil {
		t.Fatalf("retired layout tag must be ignored: %v", err)
	}
	if _, err := decodeMap([]byte(`{"v":2,"crc":"crc32:` + sum + `","entries":` + entries + `}`)); err == nil {
		t.Fatal("legacy crc32: prefix must be rejected")
	}
}

func TestDirLayoutRootEntryUsesSelfKey(t *testing.T) {
	f, rawDir := dirLayoutFs(t, nil)
	setmetaForTest(t, f, "", "mode", "0711", "uid", "3001")

	doc := readMapDoc(t, rawDir, "")
	requireKeys(t, doc, mapSelfKey)
	if doc.Entries[mapSelfKey].Mode != "0711" {
		t.Fatalf("root entry = %+v", doc.Entries[mapSelfKey])
	}
	res, err := f.resolve(context.Background(), "", true)
	if err != nil {
		t.Fatalf("resolve root: %v", err)
	}
	if res.mode != 0o711 || res.uid != 3001 {
		t.Fatalf("root resolved = %04o uid %d, want 0711 uid 3001", res.mode, res.uid)
	}
}

func TestDirLayoutChildNeverWritesOwnSidecar(t *testing.T) {
	f, rawDir := dirLayoutFs(t, nil)
	setmetaForTest(t, f, "d", "uid", "4001", "gid", "4002")
	putFileForTest(t, f, "d/x.txt", "x")

	doc := readMapDoc(t, rawDir, "")
	requireKeys(t, doc, "d")
	// d's own map only holds entries with overrides, and x.txt inherits.
	if _, err := os.Stat(filepath.Join(rawDir, "d", defaultSidecarPrefix)); !os.IsNotExist(err) {
		t.Fatalf("d must not get an empty map: %v", err)
	}
	if files := mapFiles(t, rawDir); len(files) != 1 || files[0] != defaultSidecarPrefix {
		t.Fatalf("metadata objects = %v, want only the root map", files)
	}
	meta := metadataForTest(t, f, "d/x.txt")
	if meta["uid"] != "4001" || meta["gid"] != "4002" || meta["mode"] != "0644" {
		t.Fatalf("inherited metadata = %v", meta)
	}
}

func TestDirLayoutMoveRemoveRmdirKeepMaps(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	// dir gets its owner before it has content, so its children stay sparse.
	if err := f.Mkdir(ctx, "dir"); err != nil {
		t.Fatalf("Mkdir dir: %v", err)
	}
	setmetaForTest(t, f, "dir", "uid", "6001")
	putFileForTest(t, f, "dir/a.txt", "a")
	putFileForTest(t, f, "dir/b.txt", "b")
	setmetaForTest(t, f, "dir/a.txt", "mode", "0700")

	obj, err := f.NewObject(ctx, "dir/a.txt")
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	if _, err := f.Move(ctx, obj, "dir/renamed.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	requireKeys(t, readMapDoc(t, rawDir, "dir"), "renamed.txt")
	if mode := readMapDoc(t, rawDir, "dir").Entries["renamed.txt"].Mode; mode != "0700" {
		t.Fatalf("moved mode = %q", mode)
	}

	// Moving into another directory moves the key into the destination map and
	// drops the now-empty source map object.
	moved, err := f.NewObject(ctx, "dir/renamed.txt")
	if err != nil {
		t.Fatalf("NewObject moved: %v", err)
	}
	if _, err := f.Move(ctx, moved, "other/deep.txt"); err != nil {
		t.Fatalf("Move across dirs: %v", err)
	}
	requireKeys(t, readMapDoc(t, rawDir, "other"), "deep.txt")
	if mode := readMapDoc(t, rawDir, "other").Entries["deep.txt"].Mode; mode != "0700" {
		t.Fatalf("cross-dir moved mode = %q", mode)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "dir", defaultSidecarPrefix)); !os.IsNotExist(err) {
		t.Fatalf("empty source map must be removed: %v", err)
	}

	b, err := f.NewObject(ctx, "dir/b.txt")
	if err != nil {
		t.Fatalf("NewObject b: %v", err)
	}
	if err := b.Remove(ctx); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	deep, err := f.NewObject(ctx, "other/deep.txt")
	if err != nil {
		t.Fatalf("NewObject deep: %v", err)
	}
	if err := deep.Remove(ctx); err != nil {
		t.Fatalf("Remove deep: %v", err)
	}

	// Rmdir removes the directory's own map object and its parent key.
	if err := f.Rmdir(ctx, "other"); err != nil {
		t.Fatalf("Rmdir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "other")); !os.IsNotExist(err) {
		t.Fatalf("other still exists: %v", err)
	}
	requireKeys(t, readMapDoc(t, rawDir, ""), "dir")

	// Purge the remaining tree, keeping only the layout declaration.
	if err := f.Purge(ctx, "dir"); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	requireKeys(t, readMapDoc(t, rawDir, ""), "")
	if files := mapFiles(t, rawDir); len(files) != 1 || files[0] != defaultSidecarPrefix {
		t.Fatalf("metadata objects after purge = %v, want only the root map", files)
	}
}

func TestDirLayoutCorruptMapFailsClosed(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	putFileForTest(t, f, "a.txt", "a")
	setmetaForTest(t, f, "a.txt", "mode", "0700")

	mapPath := filepath.Join(rawDir, defaultSidecarPrefix)
	if err := os.WriteFile(mapPath, []byte("{ not json"), 0o644); err != nil {
		t.Fatalf("corrupt map: %v", err)
	}
	before, err := os.ReadFile(mapPath)
	if err != nil {
		t.Fatalf("read map: %v", err)
	}

	if _, err := f.List(ctx, ""); err == nil {
		t.Fatal("List must fail on a corrupt map")
	}
	obj, err := f.NewObject(ctx, "a.txt")
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	if _, err := obj.(fs.Metadataer).Metadata(ctx); err == nil {
		t.Fatal("Metadata must fail on a corrupt map")
	}
	if err := obj.(fs.SetMetadataer).SetMetadata(ctx, fs.Metadata{"mode": "0755"}); err == nil {
		t.Fatal("SetMetadata must refuse to modify a corrupt map")
	}
	if _, err := f.Command(ctx, "setmeta", []string{"a.txt"}, map[string]string{"mode": "0755"}); err == nil {
		t.Fatal("setmeta must refuse to modify a corrupt map")
	}
	after, err := os.ReadFile(mapPath)
	if err != nil {
		t.Fatalf("read map: %v", err)
	}
	if string(after) != string(before) {
		t.Fatal("a corrupt map must never be rewritten")
	}

	// A mount (a fresh Fs) refuses to start rather than serve wrong metadata.
	if _, err := NewFs(ctx, "test", "", testConfig(rawDir, map[string]string{"sidecar_layout": layoutDir})); err == nil {
		t.Fatal("NewFs must fail on a corrupt root map")
	}
}

func TestDirLayoutOnCorruptWarnServesDefaults(t *testing.T) {
	ctx := context.Background()
	// A non-zero cache_ttl is what makes the second read a cache hit: with
	// cache_ttl=0 every read reloads and the cached-state path is never taken.
	f, rawDir := dirLayoutFs(t, map[string]string{"on_corrupt": onCorruptWarn, "cache_ttl": "5m"})
	putFileForTest(t, f, "a.txt", "a")
	setmetaForTest(t, f, "a.txt", "mode", "0700")

	mapPath := filepath.Join(rawDir, defaultSidecarPrefix)
	if err := os.WriteFile(mapPath, []byte("{ not json"), 0o644); err != nil {
		t.Fatalf("corrupt map: %v", err)
	}
	// Forget the cached state so the next read actually loads the corruption.
	f.dropAllMaps()
	before, _ := os.ReadFile(mapPath)

	if meta := metadataForTest(t, f, "a.txt"); meta["mode"] != "0644" {
		t.Fatalf("metadata = %v, want the default mode", meta)
	}
	if _, err := f.List(ctx, ""); err != nil {
		t.Fatalf("List with on_corrupt=warn: %v", err)
	}
	// "Serve defaults" must hold for every read, including the ones served from
	// the cached corrupt state: the first read used to succeed and every later
	// one to fail with the corruption error.
	for i := 0; i < 3; i++ {
		if meta := metadataForTest(t, f, "a.txt"); meta["mode"] != "0644" {
			t.Fatalf("read %d: metadata = %v, want the default mode", i, meta)
		}
		if _, err := f.List(ctx, ""); err != nil {
			t.Fatalf("read %d: List with on_corrupt=warn: %v", i, err)
		}
	}
	if stats := f.cacheStatsSnapshot(); stats["corrupt_maps"] != 1 {
		t.Fatalf("cachestats = %v, want the corrupt map to stay visible", stats)
	}
	if _, err := f.Command(ctx, "setmeta", []string{"a.txt"}, map[string]string{"mode": "0755"}); err == nil {
		t.Fatal("writes must still be refused on a corrupt map")
	}
	if after, _ := os.ReadFile(mapPath); string(after) != string(before) {
		t.Fatal("a corrupt map must never be overwritten")
	}
}

func TestDirLayoutMismatchIsRejected(t *testing.T) {
	ctx := context.Background()

	// Sparse data opened with sidecar_layout=dir.
	sparseDir := t.TempDir()
	sparse := newTestFs(t, sparseDir, nil)
	putFileForTest(t, sparse, "a.txt", "a")
	setmetaForTest(t, sparse, "a.txt", "mode", "0700")
	if _, err := NewFs(ctx, "test", "", testConfig(sparseDir, map[string]string{"sidecar_layout": layoutDir})); err == nil || !strings.Contains(err.Error(), "refusing to mix layouts") {
		t.Fatalf("dir layout over sparse data: err = %v", err)
	}

	// Dir data opened with sidecar_layout=sparse.
	dirDir := t.TempDir()
	dirFs := newTestFs(t, dirDir, map[string]string{"sidecar_layout": layoutDir})
	putFileForTest(t, dirFs, "a.txt", "a")
	setmetaForTest(t, dirFs, "a.txt", "mode", "0700")
	if _, err := NewFs(ctx, "test", "", testConfig(dirDir, nil)); err == nil || !strings.Contains(err.Error(), "refusing to mix layouts") {
		t.Fatalf("sparse layout over dir data: err = %v", err)
	}

	// Late evidence: a stray per-entry sidecar in a subdirectory is rejected by
	// the dir layout, and a stray directory map is rejected by the sparse one.
	writeFile(t, filepath.Join(dirDir, "sub", defaultSidecarPrefix+".stray"), `{"v":1,"mode":"0700"}`)
	if _, err := dirFs.List(ctx, "sub"); err == nil || !strings.Contains(err.Error(), "refusing to mix layouts") {
		t.Fatalf("dir List with a sparse sidecar: err = %v", err)
	}
	writeFile(t, filepath.Join(sparseDir, "sub2", defaultSidecarPrefix), `{"v":2,"entries":{}}`)
	if _, err := sparse.List(ctx, "sub2"); err == nil || !strings.Contains(err.Error(), "refusing to mix layouts") {
		t.Fatalf("sparse List with a directory map: err = %v", err)
	}
}

func TestDirLayoutProxyLinks(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, map[string]string{"proxy_links": "true"})
	const target = "target.txt"
	putLinkForTest(t, f, "link.txt.rclonelink", target)

	// Only the directory map exists at rest: no `.rclonelink` payload.
	if files := mapFiles(t, rawDir); len(files) != 1 || files[0] != defaultSidecarPrefix {
		t.Fatalf("objects at rest = %v, want only the root map", files)
	}
	doc := readMapDoc(t, rawDir, "")
	requireKeys(t, doc, "link.txt")
	if doc.Entries["link.txt"].Symlink != target {
		t.Fatalf("link entry = %+v", doc.Entries["link.txt"])
	}

	entries, err := f.List(ctx, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 1 || entries[0].Remote() != "link.txt.rclonelink" {
		t.Fatalf("List = %v, want the emulated link", entries)
	}
	obj, err := f.NewObject(ctx, "link.txt.rclonelink")
	if err != nil {
		t.Fatalf("NewObject link: %v", err)
	}
	if got := readObjectForTest(t, obj); got != target {
		t.Fatalf("link target = %q, want %q", got, target)
	}
	if err := obj.Remove(ctx); err != nil {
		t.Fatalf("Remove link: %v", err)
	}
	requireKeys(t, readMapDoc(t, rawDir, ""), "")
}

func TestDirLayoutSubpathRootUsesParentMap(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFsAt(t, rawDir, "sub", map[string]string{"sidecar_layout": layoutDir})

	// The root entry gains its metadata before it has content, so x.txt
	// inherits it (a later change would freeze the child instead).
	if err := os.MkdirAll(filepath.Join(rawDir, "sub"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	setmetaForTest(t, f, "", "mode", "0710", "uid", "5001")
	writeFile(t, filepath.Join(rawDir, "sub", "x.txt"), "x")
	doc := readMapDoc(t, rawDir, "")
	requireKeys(t, doc, "sub")
	if doc.Entries["sub"].Mode != "0710" {
		t.Fatalf("subpath root entry = %+v", doc.Entries["sub"])
	}
	if meta := metadataForTest(t, f, "x.txt"); meta["uid"] != "5001" {
		t.Fatalf("inherited uid = %v", meta)
	}

	// Removing the subpath root drops the key in the parent map, and the map
	// inside the removed directory goes with it.
	if err := os.Remove(filepath.Join(rawDir, "sub", "x.txt")); err != nil {
		t.Fatalf("remove payload: %v", err)
	}
	if err := f.Rmdir(ctx, ""); err != nil {
		t.Fatalf("Rmdir root: %v", err)
	}
	requireKeys(t, readMapDoc(t, rawDir, ""), "")
}

func TestDirLayoutCoalescesUpdatesPerMap(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, map[string]string{"writeback_delay": "1h"})
	putFileForTest(t, f, "a.txt", "a")
	putFileForTest(t, f, "b.txt", "b")

	for _, remote := range []string{"a.txt", "b.txt"} {
		obj, err := f.NewObject(ctx, remote)
		if err != nil {
			t.Fatalf("NewObject(%q): %v", remote, err)
		}
		if err := obj.(fs.SetMetadataer).SetMetadata(ctx, fs.Metadata{"mode": "0700"}); err != nil {
			t.Fatalf("SetMetadata(%q): %v", remote, err)
		}
	}
	// Debounced: nothing is uploaded yet, and both updates live in one map.
	if _, err := os.Stat(filepath.Join(rawDir, defaultSidecarPrefix)); !os.IsNotExist(err) {
		t.Fatalf("map written before the writeback delay: %v", err)
	}
	stats := f.cacheStatsSnapshot()
	if stats["dirty_maps"] != 1 || stats["pending_writes"] != 1 {
		t.Fatalf("cachestats = %v, want one dirty map and one pending write", stats)
	}

	// A shutdown flush writes the whole map once, with both entries.
	if err := f.flushAllPending(ctx); err != nil {
		t.Fatalf("flushAllPending: %v", err)
	}
	requireKeys(t, readMapDoc(t, rawDir, ""), "a.txt", "b.txt")
	if stats := f.cacheStatsSnapshot(); stats["dirty_maps"] != 0 {
		t.Fatalf("dirty maps after flush = %v", stats["dirty_maps"])
	}
}

func TestDirLayoutRepairSalvagesCorruptMap(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	putFileForTest(t, f, "a.txt", "a")
	putFileForTest(t, f, "b.txt", "b")

	mapPath := filepath.Join(rawDir, defaultSidecarPrefix)
	// Valid document with a wrong checksum: decodeMap rejects it, salvage keeps
	// the entries it can parse.
	damaged := `{"v":2,"crc":"00000000","entries":{"a.txt":{"mode":"0700"},"b.txt":{"mode":"0600"},"bad/name":{}}}` + "\n"
	if err := os.WriteFile(mapPath, []byte(damaged), 0o644); err != nil {
		t.Fatalf("write damaged map: %v", err)
	}

	check, err := f.Command(ctx, "repair", nil, nil)
	if err != nil {
		t.Fatalf("repair check: %v", err)
	}
	report, ok := check.(*repairReport)
	if !ok {
		t.Fatalf("repair returned %T", check)
	}
	if len(report.Corrupt) == 0 || report.WouldRepair != 1 || report.Repaired != 0 {
		t.Fatalf("dry-run report = %+v", report)
	}
	if payload, _ := os.ReadFile(mapPath); string(payload) != damaged {
		t.Fatal("a dry run must not modify the map")
	}

	if _, err := f.Command(ctx, "repair", nil, map[string]string{"dry_run": "false"}); err == nil {
		t.Fatal("repair must refuse to write without confirm=REPAIR")
	}
	done, err := f.Command(ctx, "repair", nil, map[string]string{"dry_run": "false", "confirm": "REPAIR"})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	report, ok = done.(*repairReport)
	if !ok || report.Repaired != 1 || len(report.Quarantined) != 1 {
		t.Fatalf("repair report = %+v", report)
	}
	if _, err := os.Stat(filepath.Join(rawDir, report.Quarantined[0])); err != nil {
		t.Fatalf("quarantine %q missing: %v", report.Quarantined[0], err)
	}

	// The repaired map is valid and keeps the salvageable entries only.
	doc := readMapDoc(t, rawDir, "")
	requireKeys(t, doc, "a.txt", "b.txt")
	if meta := metadataForTest(t, f, "a.txt"); meta["mode"] != "0700" {
		t.Fatalf("salvaged metadata = %v", meta)
	}
}

func TestDirLayoutRepairDropsOrphansAndTemp(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	putFileForTest(t, f, "a.txt", "a")
	setmetaForTest(t, f, "a.txt", "mode", "0700")

	// Orphan entries and stale staging objects of an interrupted write.
	if _, err := f.mapApply(ctx, "gone.txt", &sidecarData{Version: sidecarSchemaVersion, Mode: "0644"}, time.Now()); err != nil {
		t.Fatalf("mapApply: %v", err)
	}
	if err := f.mapWrite(ctx, ""); err != nil {
		t.Fatalf("mapWrite: %v", err)
	}
	tmpPaths := []string{
		filepath.Join(rawDir, defaultSidecarPrefix+mapTempPrefix+".4242-1"),
		filepath.Join(rawDir, defaultSidecarPrefix+mapTempPrefix+".4242-2"),
	}
	for _, tmpPath := range tmpPaths {
		writeFile(t, tmpPath, `{"v":2,"entries":{}}`)
	}

	if _, err := f.Command(ctx, "repair", nil, map[string]string{
		"dry_run":        "false",
		"confirm":        "REPAIR",
		"remove_orphans": "true",
		"min_age":        "0s",
	}); err != nil {
		t.Fatalf("repair: %v", err)
	}
	requireKeys(t, readMapDoc(t, rawDir, ""), "a.txt")
	for _, tmpPath := range tmpPaths {
		if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
			t.Fatalf("staging object %q still present: %v", tmpPath, err)
		}
	}
}

func TestDirLayoutInheritsParentMode(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, map[string]string{"inherit_parent_mode": "true"})
	if err := f.Mkdir(ctx, "d"); err != nil {
		t.Fatalf("Mkdir d: %v", err)
	}
	setmetaForTest(t, f, "d", "mode", "0750")
	putFileForTest(t, f, "d/x.txt", "x")

	// The child has no metadata of its own: it resolves from d's map entry,
	// with the file mask applied.
	if meta := metadataForTest(t, f, "d/x.txt"); meta["mode"] != "0640" {
		t.Fatalf("d/x.txt metadata = %v, want mode 0640", meta)
	}
	// A file matching the inherited mode stays out of its own map (which is
	// removed entirely when empty).
	setmetaForTest(t, f, "d/x.txt", "mode", "0640")
	if _, err := os.Stat(filepath.Join(rawDir, "d", defaultSidecarPrefix)); !os.IsNotExist(err) {
		t.Fatalf("d must not gain a map for an inherited mode: %v", err)
	}

	// A directory chmod freezes the sparse child at its current mode, in the
	// same per-directory map, and only covers entries created afterwards.
	setmetaForTest(t, f, "d", "mode", "0710")
	if meta := metadataForTest(t, f, "d/x.txt"); meta["mode"] != "0640" {
		t.Fatalf("d/x.txt metadata after parent chmod = %v, want the pinned mode 0640", meta)
	}
	requireKeys(t, readMapDoc(t, rawDir, "d"), "x.txt")

	putFileForTest(t, f, "d/new.txt", "y")
	if meta := metadataForTest(t, f, "d/new.txt"); meta["mode"] != "0600" {
		t.Fatalf("d/new.txt metadata = %v, want the new inherited mode 0600", meta)
	}
	requireKeys(t, readMapDoc(t, rawDir, "d"), "x.txt")

	// A child's own override is never rewritten by a later parent chmod; the
	// sparse sibling is frozen at the mode it had at that point.
	setmetaForTest(t, f, "d/x.txt", "mode", "0604")
	setmetaForTest(t, f, "d", "mode", "0750")
	if meta := metadataForTest(t, f, "d/x.txt"); meta["mode"] != "0604" {
		t.Fatalf("d/x.txt metadata after own override = %v, want mode 0604", meta)
	}
	requireKeys(t, readMapDoc(t, rawDir, "d"), "new.txt", "x.txt")
}

// A directory chmod that makes a child's recorded mode the inherited one drops
// that key from the parent's map: it no longer overrides anything, and an empty
// map is removed instead of written.
func TestDirLayoutChmodDirDropsRedundantChildKey(t *testing.T) {
	f, rawDir := dirLayoutFs(t, map[string]string{"inherit_parent_mode": "true"})
	ctx := context.Background()
	if err := f.Mkdir(ctx, "d"); err != nil {
		t.Fatalf("Mkdir d: %v", err)
	}
	setmetaForTest(t, f, "d", "mode", "0750")
	putFileForTest(t, f, "d/gone.txt", "x")
	putFileForTest(t, f, "d/kept.txt", "x")
	setmetaForTest(t, f, "d/gone.txt", "mode", "0644")
	setmetaForTest(t, f, "d/kept.txt", "mode", "0600")
	requireKeys(t, readMapDoc(t, rawDir, "d"), "gone.txt", "kept.txt")

	// 0755 makes 0644 the inherited mode of d/gone.txt while d/kept.txt keeps
	// its own 0600.
	setmetaForTest(t, f, "d", "mode", "0755")

	requireKeys(t, readMapDoc(t, rawDir, "d"), "kept.txt")
	if meta := metadataForTest(t, f, "d/gone.txt"); meta["mode"] != "0644" {
		t.Fatalf("d/gone.txt metadata = %v, want the inherited mode 0644", meta)
	}
	if meta := metadataForTest(t, f, "d/kept.txt"); meta["mode"] != "0600" {
		t.Fatalf("d/kept.txt metadata = %v, want its own mode 0600", meta)
	}

	// Once the last override becomes redundant too, the map object goes away.
	if err := f.Mkdir(ctx, "e"); err != nil {
		t.Fatalf("Mkdir e: %v", err)
	}
	setmetaForTest(t, f, "e", "mode", "0750")
	putFileForTest(t, f, "e/only.txt", "x")
	setmetaForTest(t, f, "e/only.txt", "mode", "0644")
	requireKeys(t, readMapDoc(t, rawDir, "e"), "only.txt")

	// 0755 makes 0644 what e/only.txt inherits: the map holds no override any
	// more and is removed instead of written empty.
	setmetaForTest(t, f, "e", "mode", "0755")
	if _, err := os.Stat(filepath.Join(rawDir, "e", defaultSidecarPrefix)); !os.IsNotExist(err) {
		t.Fatalf("e must drop its empty map: %v", err)
	}
	if meta := metadataForTest(t, f, "e/only.txt"); meta["mode"] != "0644" {
		t.Fatalf("e/only.txt metadata = %v, want the inherited mode 0644", meta)
	}
}

func TestDirLayoutMapSizeCapFailsClosed(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, map[string]string{"map_max_bytes": "300b"})

	var failures int
	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("f%02d.txt", i)
		putFileForTest(t, f, name, "x")
		if _, err := f.Command(ctx, "setmeta", []string{name}, map[string]string{"mode": "0700"}); err != nil {
			failures++
		}
	}
	if failures == 0 {
		t.Fatal("expected the map size cap to reject at least one write")
	}

	// Whatever was rejected, the object on the remote stays a valid document
	// below the cap, and every entry it holds still resolves.
	doc := readMapDoc(t, rawDir, "")
	if payload, err := os.ReadFile(filepath.Join(rawDir, defaultSidecarPrefix)); err != nil || len(payload) > 300 {
		t.Fatalf("map on disk = %d bytes (err %v), want <= 300", len(payload), err)
	}
	if len(doc.Entries) == 0 || len(doc.Entries) >= 20 {
		t.Fatalf("map holds %d entries, want a partial write stopped by the cap", len(doc.Entries))
	}
	for name := range doc.Entries {
		if meta := metadataForTest(t, f, name); meta["mode"] != "0700" {
			t.Fatalf("%s metadata = %v", name, meta)
		}
	}
}

// The directory map layout applies the same btime policy: the epoch is never
// stored, and store_btime=false drops a non-zero btime from every write.
func TestDirLayoutBTimeStoragePolicy(t *testing.T) {
	ctx := context.Background()

	t.Run("epoch is not stored", func(t *testing.T) {
		f, rawDir := dirLayoutFs(t, nil)
		putFileForTest(t, f, "a.txt", "x")
		setmetaForTest(t, f, "a.txt", "mode", "0700", "btime", "1970-01-01T00:00:00Z")

		doc := readMapDoc(t, rawDir, "")
		entry, ok := doc.Entries["a.txt"]
		if !ok || entry.Mode != "0700" || entry.BTime != "" {
			t.Fatalf("map entry = %+v (present=%v), want mode 0700 and no btime", entry, ok)
		}
		res, err := f.resolve(ctx, "a.txt", false)
		if err != nil {
			t.Fatalf("resolve(a.txt): %v", err)
		}
		if res.hasBTime {
			t.Fatalf("resolved btime = %v, want none", res.btime)
		}
	})

	t.Run("store_btime=false", func(t *testing.T) {
		f, rawDir := dirLayoutFs(t, map[string]string{"store_btime": "false"})
		putFileForTest(t, f, "a.txt", "x")
		setmetaForTest(t, f, "a.txt", "btime", "2026-11-22T08:00:00Z")
		setmetaForTest(t, f, "a.txt", "mode", "0700", "btime", "2026-11-22T08:00:00Z")

		doc := readMapDoc(t, rawDir, "")
		entry, ok := doc.Entries["a.txt"]
		if !ok || entry.Mode != "0700" || entry.BTime != "" {
			t.Fatalf("map entry = %+v (present=%v), want mode 0700 and no btime", entry, ok)
		}
		res, err := f.resolve(ctx, "a.txt", false)
		if err != nil {
			t.Fatalf("resolve(a.txt): %v", err)
		}
		if res.hasBTime {
			t.Fatalf("resolved btime = %v, want none", res.btime)
		}
	})
}

// Concurrent writers of the same map must not lose updates.
func TestDirLayoutConcurrentMapWritesNoLostUpdate(t *testing.T) {
	const (
		workers = 8
		perGoro = 8
	)
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, map[string]string{"writeback_workers": "8"})

	want := make([]string, 0, workers*perGoro)
	for i := 0; i < workers*perGoro; i++ {
		want = append(want, fmt.Sprintf("f%02d.txt", i))
	}
	sort.Strings(want)

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		errCh []error
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := 0; j < perGoro; j++ {
				name := fmt.Sprintf("f%02d.txt", w*perGoro+j)
				sc := &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"}
				if _, err := f.mapApply(ctx, name, sc, time.Now()); err != nil {
					mu.Lock()
					errCh = append(errCh, fmt.Errorf("mapApply(%q): %w", name, err))
					mu.Unlock()
					return
				}
				if err := f.mapWrite(ctx, ""); err != nil {
					mu.Lock()
					errCh = append(errCh, fmt.Errorf("mapWrite after %q: %w", name, err))
					mu.Unlock()
					return
				}
			}
		}(w)
	}
	wg.Wait()
	for _, err := range errCh {
		t.Fatalf("concurrent map write: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(rawDir, defaultSidecarPrefix))
	if err != nil {
		t.Fatalf("read root map: %v", err)
	}
	entries, err := decodeMap(raw)
	if err != nil {
		t.Fatalf("root map is not a valid map after concurrent writes: %v", err)
	}
	got := make([]string, 0, len(entries))
	for key := range entries {
		got = append(got, key)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("root map holds %d entries (%v), want %d", len(got), got, len(want))
	}
	if leftovers := mapStagingLeftovers(t, rawDir, ""); len(leftovers) != 0 {
		t.Fatalf("staging objects left behind: %v", leftovers)
	}
}

// Declaring the layout must be serialised: concurrent writes of other maps (each
// of which declares the root map) and of the root's own entries must collapse
// into one valid root map that keeps every entry.
func TestDirLayoutConcurrentEnsureRootMap(t *testing.T) {
	const (
		dirs    = 8
		rootKey = "r.txt"
	)
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, map[string]string{"writeback_workers": "8"})

	for i := 0; i < dirs; i++ {
		if err := f.Mkdir(ctx, fmt.Sprintf("d%d", i)); err != nil {
			t.Fatalf("Mkdir d%d: %v", i, err)
		}
	}

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		errCh []error
	)
	record := func(err error) {
		mu.Lock()
		errCh = append(errCh, err)
		mu.Unlock()
	}

	for i := 0; i < dirs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			dir := fmt.Sprintf("d%d", i)
			abs := dir + "/f.txt"
			for j := 0; j < 10; j++ {
				sc := &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"}
				if _, err := f.mapApply(ctx, abs, sc, time.Now()); err != nil {
					record(fmt.Errorf("mapApply(%q): %w", abs, err))
					return
				}
				if err := f.mapWrite(ctx, dir); err != nil {
					record(fmt.Errorf("mapWrite(%q): %w", dir, err))
					return
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 10; j++ {
			sc := &sidecarData{Version: sidecarSchemaVersion, Mode: "0750"}
			if _, err := f.mapApply(ctx, rootKey, sc, time.Now()); err != nil {
				record(fmt.Errorf("mapApply(%q): %w", rootKey, err))
				return
			}
			if err := f.mapWrite(ctx, ""); err != nil {
				record(fmt.Errorf("mapWrite(root): %w", err))
				return
			}
		}
	}()
	wg.Wait()
	for _, err := range errCh {
		t.Fatalf("concurrent root declaration: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(rawDir, defaultSidecarPrefix))
	if err != nil {
		t.Fatalf("read root map: %v", err)
	}
	entries, err := decodeMap(raw)
	if err != nil {
		t.Fatalf("root map is not valid after concurrent declarations: %v", err)
	}
	if _, ok := entries[rootKey]; !ok {
		t.Fatalf("root map lost %q: %v", rootKey, entries)
	}
	for i := 0; i < dirs; i++ {
		doc := readMapDoc(t, rawDir, fmt.Sprintf("d%d", i))
		if _, ok := doc.Entries["f.txt"]; !ok {
			t.Fatalf("map of d%d lost its entry: %v", i, doc.Entries)
		}
	}
	if leftovers := mapStagingLeftovers(t, rawDir, ""); len(leftovers) != 0 {
		t.Fatalf("staging objects left behind: %v", leftovers)
	}
}

// Two writers staging the same map must never share the staging object, even
// when they belong to different Fs instances (a mount plus a CLI, or two hosts).
func TestDirLayoutStagingObjectIsUnique(t *testing.T) {
	const writers = 12
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	f2 := newTestFs(t, rawDir, map[string]string{"sidecar_layout": layoutDir})
	if err := os.MkdirAll(filepath.Join(rawDir, "d"), 0o755); err != nil {
		t.Fatalf("MkdirAll d: %v", err)
	}
	mapPath := f.mapPathOf("d")

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		errCh  []error
		locked = make(chan struct{})
	)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-locked
			entries := make(map[string]*sidecarData, i+1)
			for j := 0; j <= i; j++ {
				entries[fmt.Sprintf("f%02d.txt", j)] = &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"}
			}
			payload, err := encodeMap(entries)
			if err == nil {
				writer := f
				if i%2 == 1 {
					writer = f2
				}
				err = writer.putMapObject(ctx, mapPath, payload)
			}
			if err != nil {
				mu.Lock()
				errCh = append(errCh, fmt.Errorf("putMapObject #%d: %w", i, err))
				mu.Unlock()
			}
		}(i)
	}
	close(locked)
	wg.Wait()
	for _, err := range errCh {
		t.Fatalf("concurrent staging: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(rawDir, "d", defaultSidecarPrefix))
	if err != nil {
		t.Fatalf("read map of d: %v", err)
	}
	entries, err := decodeMap(raw)
	if err != nil {
		t.Fatalf("map of d is not valid after concurrent staging: %v", err)
	}
	if _, ok := entries["f00.txt"]; !ok {
		t.Fatalf("map of d lost f00.txt: %v", entries)
	}
	if leftovers := mapStagingLeftovers(t, rawDir, "d"); len(leftovers) != 0 {
		t.Fatalf("staging objects left behind: %v", leftovers)
	}
}

// mapStagingLeftovers lists the staging objects of dir below rawDir.
func mapStagingLeftovers(t *testing.T, rawDir, dir string) []string {
	t.Helper()
	pattern := filepath.Join(rawDir, dir, defaultSidecarPrefix+mapTempPrefix+"*")
	leftovers, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("glob %q: %v", pattern, err)
	}
	return leftovers
}

// A staging object left behind by an interrupted write is ignored by listings and
// does not look like sparse-layout evidence.
func TestDirLayoutStagingLeftoversAreIgnored(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	putFileForTest(t, f, "d/a.txt", "a")
	setmetaForTest(t, f, "d/a.txt", "mode", "0700")
	writeFile(t, filepath.Join(rawDir, "d", defaultSidecarPrefix+mapTempPrefix+".4242-7"), `{"v":2,"entries":{}}`)

	entries, err := f.List(ctx, "d")
	if err != nil {
		t.Fatalf("List with a stale staging object: %v", err)
	}
	if len(entries) != 1 || entries[0].Remote() != "d/a.txt" {
		t.Fatalf("entries = %v, want only d/a.txt", entries)
	}
	if meta := metadataForTest(t, f, "d/a.txt"); meta["mode"] != "0700" {
		t.Fatalf("metadata of d/a.txt = %v, want mode 0700", meta)
	}
	// A real per-entry sidecar is still rejected as the other layout.
	writeFile(t, filepath.Join(rawDir, "d", defaultSidecarPrefix+".tmpfile"), `{"v":1}`)
	if _, err := f.List(ctx, "d"); err == nil {
		t.Fatal("List accepted a per-entry sidecar under sidecar_layout=dir")
	}
}

// directoryForTest looks up the directory entry the backend exposes for remote.
func directoryForTest(t *testing.T, f *Fs, remote string) fs.Directory {
	t.Helper()
	parent := parentRemote(remote)
	entries, err := f.List(context.Background(), parent)
	if err != nil {
		t.Fatalf("List(%q): %v", parent, err)
	}
	for _, entry := range entries {
		if dir, ok := entry.(fs.Directory); ok && dir.Remote() == remote {
			return dir
		}
	}
	t.Fatalf("directory %q is not listed under %q", remote, parent)
	return nil
}

// mapStateLoaded reports whether the map of dir is held in memory.
func mapStateLoaded(f *Fs, dir string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.maps[dir]
	return ok
}

// TestDirLayoutFlushPrefixCoversOwnMap pins that flushing a subtree also persists
// the directory's own attributes: in the dir layout they are queued under the
// parent's map, which sits outside the subtree prefix. DirMove depends on it.
func TestDirLayoutFlushPrefixCoversOwnMap(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, map[string]string{"writeback_delay": "1h"})
	if err := f.Mkdir(ctx, "d"); err != nil {
		t.Fatalf("Mkdir(d): %v", err)
	}
	dir := directoryForTest(t, f, "d")
	if err := dir.(fs.SetMetadataer).SetMetadata(ctx, fs.Metadata{"mode": "0700"}); err != nil {
		t.Fatalf("SetMetadata(d): %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, defaultSidecarPrefix)); !os.IsNotExist(err) {
		t.Fatalf("root map written before the writeback delay: %v", err)
	}

	if err := f.flushPrefixPending(ctx, "d"); err != nil {
		t.Fatalf("flushPrefixPending(d): %v", err)
	}
	requireKeys(t, readMapDoc(t, rawDir, ""), "d")
	meta, err := dir.(fs.Metadataer).Metadata(ctx)
	if err != nil {
		t.Fatalf("Metadata(d): %v", err)
	}
	if meta["mode"] != "0700" {
		t.Fatalf("mode of d = %q, want 0700", meta["mode"])
	}
}

// TestDirLayoutChangeNotifyDropsTouchedMap pins that a notification for a
// directory map drops that map's cached state.
func TestDirLayoutChangeNotifyDropsTouchedMap(t *testing.T) {
	ctx := context.Background()
	f, _ := dirLayoutFs(t, nil)
	if err := f.Mkdir(ctx, "d"); err != nil {
		t.Fatalf("Mkdir(d): %v", err)
	}
	putFileForTest(t, f, "d/a.txt", "a")
	if meta := metadataForTest(t, f, "d/a.txt"); meta["mode"] == "" {
		t.Fatalf("mode of d/a.txt is empty")
	}
	if !mapStateLoaded(f, "d") {
		t.Fatal("map of d is not loaded after reading d/a.txt")
	}

	f.invalidateChangeAbs("d/"+defaultSidecarPrefix, fs.EntryObject)
	if mapStateLoaded(f, "d") {
		t.Fatal("notification for the map of d kept its state cached")
	}
	// A payload notification leaves the map alone.
	if meta := metadataForTest(t, f, "d/a.txt"); meta["mode"] == "" {
		t.Fatalf("mode of d/a.txt is empty after reload")
	}
	f.invalidateChangeAbs("d/a.txt", fs.EntryObject)
	if !mapStateLoaded(f, "d") {
		t.Fatal("payload notification dropped the map of d")
	}
}

// reversedListFs wraps a wrapped remote whose listings are returned in reverse
// order, so a test can pin behaviour that must not depend on the order in which
// a backend happens to list a directory (real backends return readdir order).
type reversedListFs struct {
	fs.Fs
}

func (r reversedListFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	entries, err := r.Fs.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := make(fs.DirEntries, len(entries))
	for i, entry := range entries {
		out[len(entries)-1-i] = entry
	}
	return out, nil
}

// TestDirLayoutRmdirKeepsMapWhenDirNotEmpty pins that a failed Rmdir of a
// non-empty directory leaves its map (and therefore its children's metadata)
// alone, whatever order the wrapped backend lists the directory in. The map is
// one of the objects a removal attempt has to step over, so a delete-as-you-go
// scan could drop it before discovering that the directory is not empty.
func TestDirLayoutRmdirKeepsMapWhenDirNotEmpty(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	if err := f.Mkdir(ctx, "d"); err != nil {
		t.Fatalf("Mkdir(d): %v", err)
	}
	putFileForTest(t, f, "d/a.txt", "a")
	setmetaForTest(t, f, "d/a.txt", "mode", "0700")
	setmetaForTest(t, f, "d", "uid", "2001")
	// Reverse the listing so the map object is inspected before a.txt.
	f.wrapped = reversedListFs{f.wrapped}

	if err := f.Rmdir(ctx, "d"); err == nil {
		t.Fatal("Rmdir of a non-empty directory must fail")
	}
	// The directory's own map, holding a.txt's attributes, must survive.
	requireKeys(t, readMapDoc(t, rawDir, "d"), "a.txt")
	if meta := metadataForTest(t, f, "d/a.txt"); meta["mode"] != "0700" {
		t.Fatalf("d/a.txt metadata after the failed Rmdir = %v, want mode 0700", meta)
	}
	// The parent's map still holds d's own attributes.
	doc := readMapDoc(t, rawDir, "")
	if _, ok := doc.Entries["d"]; !ok {
		t.Fatalf("parent map lost d's attributes: %+v", doc.Entries)
	}

	// Once the directory is genuinely empty, the rmdir fallback still works:
	// the map is removed and the directory disappears.
	if err := f.Purge(ctx, "d"); err != nil {
		t.Fatalf("Purge(d): %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "d")); !os.IsNotExist(err) {
		t.Fatalf("directory d still present after purge: %v", err)
	}
}

// TestIsMapStagingNameRequiresPrefix pins that a staging object is only
// recognised when it actually carries the sidecar prefix. Without that check a
// user object called `.tmp` (or `.tmp.<anything>`) looks like a staging object
// and is deleted by repair and by Rmdir.
func TestIsMapStagingNameRequiresPrefix(t *testing.T) {
	const prefix = ".posixmeta"
	tests := []struct {
		base string
		want bool
	}{
		{prefix + ".tmp", true},
		{prefix + ".tmp.4242-1", true},
		{prefix + ".tmp.abc", true},
		{".tmp", false},
		{".tmp.1", false},
		{"tmp", false},
		{prefix + ".tmpfile", false},
		{prefix + ".a.txt", false},
		{prefix, false},
	}
	for _, tc := range tests {
		if got := isMapStagingName(tc.base, prefix); got != tc.want {
			t.Errorf("isMapStagingName(%q) = %v, want %v", tc.base, got, tc.want)
		}
	}
}

// TestDirLayoutRepairKeepsUserDotTmpObjects pins that repair only removes the
// backend's own staging objects, never a user file that merely looks like one.
func TestDirLayoutRepairKeepsUserDotTmpObjects(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	putFileForTest(t, f, "a.txt", "a")
	setmetaForTest(t, f, "a.txt", "mode", "0700")
	// User data, not staging objects.
	userPaths := []string{
		filepath.Join(rawDir, ".tmp"),
		filepath.Join(rawDir, ".tmp.1"),
		filepath.Join(rawDir, ".tmp.keep"),
	}
	for _, path := range userPaths {
		writeFile(t, path, "user payload")
	}

	report, err := f.Command(ctx, "repair", nil, map[string]string{
		"dry_run": "false",
		"confirm": "REPAIR",
		"min_age": "0s",
	})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if r, ok := report.(*repairReport); !ok || r.Temps != 0 {
		t.Fatalf("repair removed staging objects (%+v)", report)
	}
	for _, path := range userPaths {
		payload, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("user object %q was deleted by repair: %v", path, err)
		}
		if string(payload) != "user payload" {
			t.Fatalf("user object %q was rewritten: %q", path, payload)
		}
	}
}

// failOnceMapPutFs fails the next upload of a directory map object, then
// behaves normally. It drives the transient-failure path of a metadata move
// without needing a real remote error.
type failOnceMapPutFs struct {
	fs.Fs
	mu   sync.Mutex
	left int
}

func (r *failOnceMapPutFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	if strings.HasPrefix(path.Base(src.Remote()), defaultSidecarPrefix) {
		r.mu.Lock()
		fail := r.left > 0
		if fail {
			r.left--
		}
		r.mu.Unlock()
		if fail {
			return nil, errors.New("injected map write failure")
		}
	}
	return r.Fs.Put(ctx, in, src, options...)
}

// mapKeysOrNil returns the keys of dir's map, or nil when it has none.
func mapKeysOrNil(t *testing.T, rawDir, dir string) map[string]struct{} {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join(rawDir, dir, defaultSidecarPrefix))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read map of %q: %v", dir, err)
	}
	var doc sidecarMap
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("parse map of %q: %v", dir, err)
	}
	out := make(map[string]struct{}, len(doc.Entries))
	for k := range doc.Entries {
		out[k] = struct{}{}
	}
	return out
}

// TestDirLayoutMoveKeepsMetadataWhenMapWriteFails pins that a move whose
// metadata write fails never loses the attributes: they must stay at the source
// (or land at the destination), because the payload has already moved and the
// caller must not treat a failed move as "the source had no metadata".
func TestDirLayoutMoveKeepsMetadataWhenMapWriteFails(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	for _, dir := range []string{"a", "b"} {
		if err := f.Mkdir(ctx, dir); err != nil {
			t.Fatalf("Mkdir(%s): %v", dir, err)
		}
	}
	putFileForTest(t, f, "a/f.txt", "x")
	setmetaForTest(t, f, "a/f.txt", "mode", "0700")

	// Fail the next map write: the destination map cannot be published.
	f.base = &failOnceMapPutFs{Fs: f.base, left: 1}

	obj, err := f.NewObject(ctx, "a/f.txt")
	if err != nil {
		t.Fatalf("NewObject(a/f.txt): %v", err)
	}
	if _, err := f.Move(ctx, obj, "b/f.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}

	// Flush whatever the failed move left dirty, then look at the remote.
	if err := f.flushAllPending(ctx); err != nil {
		t.Fatalf("flushAllPending: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "b", "f.txt")); err != nil {
		t.Fatalf("payload b/f.txt missing: %v", err)
	}
	aKeys := mapKeysOrNil(t, rawDir, "a")
	bKeys := mapKeysOrNil(t, rawDir, "b")
	_, inA := aKeys["f.txt"]
	_, inB := bKeys["f.txt"]
	if !inA && !inB {
		t.Fatalf("metadata of a/f.txt was lost (a=%v b=%v)", aKeys, bKeys)
	}
}

// TestDirLayoutRepairRefusesOversizedMap pins that repair does not replace a
// map it could not read with an empty one: an oversized map still holds a whole
// directory's metadata, so dropping it must be requested explicitly with
// -o reset=true.
func TestDirLayoutRepairRefusesOversizedMap(t *testing.T) {
	ctx := context.Background()
	// A bare SizeSuffix is KiB, so this is a 1 KiB map limit.
	f, rawDir := dirLayoutFs(t, map[string]string{"map_max_bytes": "1"})
	putFileForTest(t, f, "a.txt", "a")
	setmetaForTest(t, f, "a.txt", "mode", "0700")

	// Grow the map past map_max_bytes while keeping it a well-formed document.
	mapPath := filepath.Join(rawDir, defaultSidecarPrefix)
	doc, err := os.ReadFile(mapPath)
	if err != nil {
		t.Fatalf("read map: %v", err)
	}
	grown := append([]byte{}, doc...)
	for len(grown) < int(f.opt.MapMaxBytes)+1024 {
		grown = append(grown, ' ')
	}
	if err := os.WriteFile(mapPath, grown, 0o644); err != nil {
		t.Fatalf("grow map: %v", err)
	}

	report, err := f.Command(ctx, "repair", nil, map[string]string{
		"dry_run": "false",
		"confirm": "REPAIR",
	})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	r, ok := report.(*repairReport)
	if !ok {
		t.Fatalf("repair returned %T", report)
	}
	if r.Repaired != 0 || len(r.Skipped) == 0 {
		t.Fatalf("repair report = %+v, want the map to be skipped", r)
	}
	after, err := os.ReadFile(mapPath)
	if err != nil {
		t.Fatalf("read map after repair: %v", err)
	}
	if string(after) != string(grown) {
		t.Fatal("repair replaced an oversized map instead of skipping it")
	}

	// An explicit reset is the only way to drop it.
	report, err = f.Command(ctx, "repair", nil, map[string]string{
		"dry_run": "false",
		"confirm": "REPAIR",
		"reset":   "true",
	})
	if err != nil {
		t.Fatalf("repair with reset: %v", err)
	}
	if r, ok := report.(*repairReport); !ok || r.Repaired == 0 {
		t.Fatalf("repair with reset did not rewrite the map: %+v", report)
	}
	if keys := mapKeysOrNil(t, rawDir, ""); len(keys) != 0 {
		t.Fatalf("reset map still holds %v", keys)
	}
}

// TestDirLayoutRepairValidatesSalvage pins that entries salvaged out of a
// corrupt map are validated before being written back: repair must not replace
// one corrupt document with another.
func TestDirLayoutRepairValidatesSalvage(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, nil)
	putFileForTest(t, f, "good.txt", "a")
	setmetaForTest(t, f, "good.txt", "mode", "0700")

	// Wrong checksum plus entries that cannot be served: an invalid mode, a bad
	// key and an oversized symlink target.
	damaged := `{"v":2,"crc":"00000000","entries":{` +
		`"good.txt":{"mode":"0700"},` +
		`"badmode.txt":{"mode":"not-a-mode"},` +
		`"bad/name":{"mode":"0600"},` +
		`"biglink.txt":{"symlink":"` + strings.Repeat("x", maxLinkTargetSize+1) + `"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(rawDir, defaultSidecarPrefix), []byte(damaged), 0o644); err != nil {
		t.Fatalf("write damaged map: %v", err)
	}

	report, err := f.Command(ctx, "repair", nil, map[string]string{
		"dry_run": "false",
		"confirm": "REPAIR",
	})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	r, ok := report.(*repairReport)
	if !ok || r.Repaired != 1 {
		t.Fatalf("repair report = %+v", report)
	}
	requireKeys(t, readMapDoc(t, rawDir, ""), "good.txt")
	if len(r.InvalidKeys) == 0 {
		t.Fatalf("repair did not report the dropped entries: %+v", r)
	}
}

// TestDirLayoutMoveKeepsMapCached pins that a rename does not throw away the

// blockingMapReadFs blocks reads of a directory map object until release is
// closed, and otherwise honours the caller's context.
type blockingMapReadFs struct {
	fs.Fs
	entered chan struct{}
	release chan struct{}
}

func (r blockingMapReadFs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	if strings.HasSuffix(remote, defaultSidecarPrefix) {
		select {
		case r.entered <- struct{}{}:
		default:
		}
		select {
		case <-r.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return r.Fs.NewObject(ctx, remote)
}

// TestDirLayoutMapLoadWaiterIgnoresForeignCancel pins that a waiter does not
// inherit the error of the goroutine that happened to start the load: a
// cancelled stat (an interrupted `ls`, a VFS request the kernel dropped) must
// not make every concurrent reader of the same map fail with context.Canceled.
func TestDirLayoutMapLoadWaiterIgnoresForeignCancel(t *testing.T) {
	f, _ := dirLayoutFs(t, map[string]string{"cache_ttl": "5m"})
	putFileForTest(t, f, "a.txt", "a")
	setmetaForTest(t, f, "a.txt", "mode", "0700")
	f.dropAllMaps()

	blocker := blockingMapReadFs{
		Fs:      f.base,
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	f.base = blocker
	dir := f.absRemote("")

	// The first caller starts the load and is then cancelled.
	ctx1, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := f.mapStateFor(ctx1, dir)
		first <- err
	}()
	select {
	case <-blocker.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the map load never started")
	}

	// The second caller joins the in-flight load.
	type result struct {
		st  *mapState
		err error
	}
	second := make(chan result, 1)
	go func() {
		st, err := f.mapStateFor(context.Background(), dir)
		second <- result{st: st, err: err}
	}()
	time.Sleep(50 * time.Millisecond) // let it reach the wait

	cancel()
	if err := <-first; err == nil {
		t.Fatal("the cancelled caller must report its own cancellation")
	}
	close(blocker.release)

	got := <-second
	if got.err != nil {
		t.Fatalf("second caller inherited the loader's cancellation: %v", got.err)
	}
	if got.st == nil || len(got.st.entries) != 1 {
		t.Fatalf("second caller got %+v, want the loaded map", got.st)
	}
}

// map state it just updated: mapApply already made the cached state the truth,
// so dropping it only added a remote read on the next stat of either directory.
func TestDirLayoutMoveKeepsMapCached(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, map[string]string{"cache_ttl": "5m"})
	for _, dir := range []string{"a", "b"} {
		if err := f.Mkdir(ctx, dir); err != nil {
			t.Fatalf("Mkdir(%s): %v", dir, err)
		}
	}
	putFileForTest(t, f, "a/f.txt", "x")
	setmetaForTest(t, f, "a/f.txt", "mode", "0700")

	obj, err := f.NewObject(ctx, "a/f.txt")
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	if _, err := f.Move(ctx, obj, "b/f.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if !mapStateLoaded(f, "a") || !mapStateLoaded(f, "b") {
		t.Fatal("Move dropped the map state of a directory it had just updated")
	}
	// Served from the cached state, and still correct.
	if meta := metadataForTest(t, f, "b/f.txt"); meta["mode"] != "0700" {
		t.Fatalf("b/f.txt metadata = %v, want mode 0700", meta)
	}
	if keys := mapKeysOrNil(t, rawDir, "a"); len(keys) != 0 {
		t.Fatalf("source map still holds %v", keys)
	}
}

// TestDirLayoutMapByteAccountingIsExact pins that the global map byte counter
// tracks the cached maps. cache_max_size is enforced against it, so a counter
// that misses the deltas of an update stops bounding anything: it either evicts
// healthy maps or lets the cache grow past the cap.
func TestDirLayoutMapByteAccountingIsExact(t *testing.T) {
	f, _ := dirLayoutFs(t, map[string]string{"cache_ttl": "5m"})
	putFileForTest(t, f, "a.txt", "a")
	putFileForTest(t, f, "b.txt", "b")

	check := func(stage string) {
		t.Helper()
		f.mu.Lock()
		var want int64
		for _, st := range f.maps {
			want += st.size()
		}
		f.mu.Unlock()
		if got := f.cacheStatsSnapshot()["maps_bytes"]; got != want {
			t.Fatalf("%s: maps_bytes = %v, want %d", stage, got, want)
		}
	}

	// Growing updates, then shrinking ones (an override reverted to the default
	// removes the key from the map).
	for _, mode := range []string{"0700", "0600", "0400"} {
		setmetaForTest(t, f, "a.txt", "mode", mode)
		check("after setmeta mode=" + mode)
	}
	setmetaForTest(t, f, "b.txt", "mode", "0700")
	check("after setmeta b.txt")
	// Revert both to the default: the map keys disappear again.
	setmetaForTest(t, f, "a.txt", "mode", "0644")
	check("after reverting a.txt")
	setmetaForTest(t, f, "b.txt", "mode", "0644")
	check("after reverting b.txt")
}

// A map that decodeMap would refuse must never be written: repair wrote
// salvaged/deduplicated documents through writeMapDoc, which only enforced
// map_max_bytes, so an over-populated map could be rewritten and then rejected
// again on the next load.
func TestDirLayoutWriteMapDocEnforcesEntryLimit(t *testing.T) {
	ctx := context.Background()
	f, rawDir := dirLayoutFs(t, map[string]string{"map_max_entries": "2"})
	entries := map[string]*sidecarData{
		"a.txt": {Version: mapSchemaVersion, Mode: "0700"},
		"b.txt": {Version: mapSchemaVersion, Mode: "0700"},
		"c.txt": {Version: mapSchemaVersion, Mode: "0700"},
	}
	if err := f.writeMapDoc(ctx, "big", entries); err == nil {
		t.Fatalf("writeMapDoc accepted %d entries, more than map_max_entries", len(entries))
	} else if !strings.Contains(err.Error(), "map_max_entries") {
		t.Fatalf("writeMapDoc error = %v, want map_max_entries", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "big", defaultSidecarPrefix)); !os.IsNotExist(err) {
		t.Fatalf("writeMapDoc left a map behind despite refusing it: %v", err)
	}

	// Within the limit it still writes, so the guard is not simply refusing
	// everything.
	delete(entries, "c.txt")
	if err := f.writeMapDoc(ctx, "big", entries); err != nil {
		t.Fatalf("writeMapDoc with %d entries: %v", len(entries), err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "big", defaultSidecarPrefix)); err != nil {
		t.Fatalf("writeMapDoc did not write the map: %v", err)
	}
}
