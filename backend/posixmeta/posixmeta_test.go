package posixmeta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/object"

	_ "github.com/rclone/rclone/backend/local" // register the local backend for wrapped remotes
)

// TestMain installs an isolated config containing a `[local]` remote so the
// wrapped local backend can be opened without touching the developer's
// rclone.conf.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "posixmeta-test-config-")
	if err != nil {
		panic(err)
	}
	configPath := filepath.Join(dir, "rclone.conf")
	if err := os.WriteFile(configPath, []byte("[local]\ntype = local\n"), 0o600); err != nil {
		panic(err)
	}
	config.SetConfigPath(configPath)
	configfile.Install()

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// testConfig returns the default config map used by the unit tests.
func testConfig(rawDir string, extra map[string]string) configmap.Simple {
	m := configmap.Simple{
		"remote":               "local:" + rawDir,
		"default_file_mode":    "0644",
		"default_dir_mode":     "0755",
		"default_uid":          "1000",
		"default_gid":          "1000",
		"inherit_parent_owner": "true",
		"store_btime":          "true",
		"sidecar_prefix":       ".posixmeta",
		"hide_sidecars":        "true",
		"cache_ttl":            "0",
		"writeback_delay":      "0",
		"writeback_workers":    "4",
		"writeback_retry_max":  "1m",
		"pending_max_entries":  "1024",
		"cache_max_entries":    "65536",
		"cache_max_size":       "64M",
		"prefetch_workers":     "4",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// newTestFsAt builds a posixmeta Fs rooted at rawDir/root.
func newTestFsAt(t *testing.T, rawDir, root string, extra map[string]string) *Fs {
	t.Helper()
	fsi, err := NewFs(context.Background(), "test", root, testConfig(rawDir, extra))
	if err != nil {
		t.Fatalf("NewFs(root=%q): %v", root, err)
	}
	f, ok := fsi.(*Fs)
	if !ok {
		t.Fatalf("NewFs returned %T, want *Fs", fsi)
	}
	t.Cleanup(func() { _ = f.Shutdown(context.Background()) })
	return f
}

// newTestFs builds a posixmeta Fs wrapping a real local directory with
// deterministic defaults. cache_ttl/writeback_delay are zero so sidecar
// reads and writes are synchronous in tests.
func newTestFs(t *testing.T, rawDir string, extra map[string]string) *Fs {
	t.Helper()
	return newTestFsAt(t, rawDir, "", extra)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %q: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %q: %v", path, err)
	}
}

func writeSidecar(t *testing.T, rawDir, remote string, sc *sidecarData) {
	t.Helper()
	payload, err := json.Marshal(sc)
	if err != nil {
		t.Fatalf("marshal sidecar: %v", err)
	}
	writeFile(t, filepath.Join(rawDir, sidecarRel(remote)), string(payload))
}

// assertNoSidecar fails if remote has a sidecar in the current layout.
func assertNoSidecar(t *testing.T, rawDir, remote string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(rawDir, sidecarRel(remote))); !os.IsNotExist(err) {
		t.Fatalf("unexpected sidecar for %q (stat err=%v)", remote, err)
	}
}

// failingPutFs fails uploads whose name matches, so a test can drive the error
// paths of a metadata write.
type failingPutFs struct {
	fs.Fs
	match func(remote string) bool
}

func (r failingPutFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	if r.match(src.Remote()) {
		return nil, errors.New("injected write failure")
	}
	return r.Fs.Put(ctx, in, src, options...)
}

func readSidecar(t *testing.T, rawDir, remote string) sidecarData {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join(rawDir, sidecarRel(remote)))
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	var sc sidecarData
	if err := json.Unmarshal(payload, &sc); err != nil {
		t.Fatalf("unmarshal sidecar: %v", err)
	}
	return sc
}

func uint32Ptr(v uint32) *uint32 { return &v }

// sidecarRel returns the sidecar path (relative to the wrapped root) of a test
// remote, e.g. "d/x.txt" -> "d/.posixmeta.x.txt".
func sidecarRel(remote string) string {
	return sidecarPathFor(defaultSidecarPrefix, remote)
}

// isTestSidecar reports whether remote names a sidecar of the current layout.
func isTestSidecar(remote string) bool {
	base := filepath.Base(remote)
	return base == defaultSidecarPrefix || strings.HasPrefix(base, defaultSidecarPrefix+".")
}

func TestParseOctalMode(t *testing.T) {
	tests := []struct {
		in       string
		want     os.FileMode
		wantErr  bool
		fallback os.FileMode
	}{
		{in: "0644", want: 0o644},
		{in: "644", want: 0o644},
		{in: "0o750", want: 0o750},
		{in: "0O755", want: 0o755},
		{in: "  0700  ", want: 0o700},
		{in: "", want: 0o755, fallback: 0o755},
		{in: "999", wantErr: true},
		{in: "not-a-mode", wantErr: true},
	}
	for _, tc := range tests {
		got, err := parseOctalMode(tc.in, tc.fallback)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseOctalMode(%q) = %v, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseOctalMode(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseOctalMode(%q) = %04o, want %04o", tc.in, got, tc.want)
		}
	}
}

func TestAncestorDirs(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{in: "", want: nil},
		{in: "a", want: nil},
		{in: "a/b", want: []string{"a"}},
		{in: "a/b/c", want: []string{"a/b", "a"}},
		{in: "/a/b/", want: []string{"a"}},
	}
	for _, tc := range tests {
		got := ancestorDirs(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("ancestorDirs(%q) = %v, want %v", tc.in, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("ancestorDirs(%q) = %v, want %v", tc.in, got, tc.want)
				break
			}
		}
	}
}

func TestNewFsValidation(t *testing.T) {
	base := func() configmap.Simple {
		return configmap.Simple{
			"remote":            "local:" + t.TempDir(),
			"default_file_mode": "0644",
			"default_dir_mode":  "0755",
		}
	}

	t.Run("missing remote", func(t *testing.T) {
		m := base()
		delete(m, "remote")
		if _, err := NewFs(context.Background(), "test", "", m); err == nil {
			t.Fatal("expected error for missing remote")
		}
	})

	t.Run("suffix with slash", func(t *testing.T) {
		m := base()
		m["sidecar_prefix"] = "bad/suffix"
		if _, err := NewFs(context.Background(), "test", "", m); err == nil {
			t.Fatal("expected error for sidecar_prefix containing '/'")
		}
	})

	t.Run("invalid default file mode", func(t *testing.T) {
		m := base()
		m["default_file_mode"] = "not-octal"
		if _, err := NewFs(context.Background(), "test", "", m); err == nil {
			t.Fatal("expected error for invalid default_file_mode")
		}
	})
}

func TestBuildSparseSidecar(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, nil)

	btime := time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		remote  string
		isDir   bool
		desired resolvedMeta
		check   func(t *testing.T, sc *sidecarData)
	}{
		{
			name:   "all defaults -> nil",
			remote: "a.txt",
			desired: resolvedMeta{
				mode: 0o644, hasMode: true,
				uid: 1000, hasUID: true,
				gid: 1000, hasGID: true,
			},
			check: func(t *testing.T, sc *sidecarData) {
				if sc != nil {
					t.Fatalf("expected nil sparse sidecar, got %+v", sc)
				}
			},
		},
		{
			name:   "dir defaults -> nil",
			remote: "d",
			isDir:  true,
			desired: resolvedMeta{
				mode: 0o755, hasMode: true,
				uid: 1000, hasUID: true,
				gid: 1000, hasGID: true,
			},
			check: func(t *testing.T, sc *sidecarData) {
				if sc != nil {
					t.Fatalf("expected nil sparse sidecar, got %+v", sc)
				}
			},
		},
		{
			name:   "mode override",
			remote: "a.txt",
			desired: resolvedMeta{
				mode: 0o750, hasMode: true,
				uid: 1000, hasUID: true,
				gid: 1000, hasGID: true,
			},
			check: func(t *testing.T, sc *sidecarData) {
				if sc == nil || sc.Mode != "0750" {
					t.Fatalf("expected mode 0750, got %+v", sc)
				}
				if sc.UID != nil || sc.GID != nil {
					t.Fatalf("uid/gid must remain sparse, got %+v", sc)
				}
			},
		},
		{
			name:   "uid and gid override",
			remote: "a.txt",
			desired: resolvedMeta{
				mode: 0o644, hasMode: true,
				uid: 2001, hasUID: true,
				gid: 2002, hasGID: true,
			},
			check: func(t *testing.T, sc *sidecarData) {
				if sc == nil || sc.UID == nil || *sc.UID != 2001 || sc.GID == nil || *sc.GID != 2002 {
					t.Fatalf("expected uid/gid 2001/2002, got %+v", sc)
				}
				if sc.Mode != "" {
					t.Fatalf("mode must remain sparse, got %+v", sc)
				}
			},
		},
		{
			name:   "btime and symlink",
			remote: "a.txt",
			desired: resolvedMeta{
				mode: 0o644, hasMode: true,
				uid: 1000, hasUID: true,
				gid: 1000, hasGID: true,
				btime: btime, hasBTime: true,
				symlink: "/target",
			},
			check: func(t *testing.T, sc *sidecarData) {
				if sc == nil {
					t.Fatal("expected sidecar")
				}
				if sc.BTime != "2026-11-22T08:00:00Z" {
					t.Fatalf("btime = %q", sc.BTime)
				}
				if sc.Symlink != "/target" {
					t.Fatalf("symlink = %q", sc.Symlink)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sc := f.buildSparseSidecar(ctx, tc.remote, tc.isDir, tc.desired)
			tc.check(t, sc)
		})
	}
}

// A zero-value btime (the epoch) carries no information: it is never stored,
// even when another attribute keeps the sidecar alive.
func TestBuildSparseSidecarNeverStoresZeroBTime(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, nil)

	epoch := time.Unix(0, 0).UTC()
	for _, bt := range []time.Time{
		{},
		epoch,
		epoch.In(time.FixedZone("CET", 3600)),
	} {
		sc := f.buildSparseSidecar(ctx, "a.txt", false, resolvedMeta{btime: bt, hasBTime: true})
		if sc != nil {
			t.Fatalf("btime %v: expected no sidecar, got %+v", bt, sc)
		}
	}

	sc := f.buildSparseSidecar(ctx, "a.txt", false, resolvedMeta{
		mode: 0o700, hasMode: true,
		btime: epoch, hasBTime: true,
	})
	if sc == nil || sc.Mode != "0700" || sc.BTime != "" {
		t.Fatalf("expected a mode-only sidecar, got %+v", sc)
	}
}

// store_btime=false drops btime from every write path but keeps the other
// attributes (and the resulting sidecar) intact.
func TestBuildSparseSidecarStoreBTimeDisabled(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"store_btime": "false"})

	btime := time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC)
	sc := f.buildSparseSidecar(ctx, "a.txt", false, resolvedMeta{btime: btime, hasBTime: true})
	if sc != nil {
		t.Fatalf("expected no sidecar, got %+v", sc)
	}

	sc = f.buildSparseSidecar(ctx, "a.txt", false, resolvedMeta{
		mode: 0o700, hasMode: true,
		btime: btime, hasBTime: true,
	})
	if sc == nil || sc.Mode != "0700" || sc.BTime != "" {
		t.Fatalf("expected a mode-only sidecar, got %+v", sc)
	}
}

func TestSetMetadataNeverStoresZeroBTime(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, nil)

	writeFile(t, filepath.Join(rawDir, "x.txt"), "x")
	setmetaForTest(t, f, "x.txt", "mode", "0700", "btime", "1970-01-01T00:00:00Z")

	if sc := readSidecar(t, rawDir, "x.txt"); sc.Mode != "0700" || sc.BTime != "" {
		t.Fatalf("sidecar = %+v, want mode 0700 and no btime", sc)
	}
	res, err := f.resolve(ctx, "x.txt", false)
	if err != nil {
		t.Fatalf("resolve(x.txt): %v", err)
	}
	if res.hasBTime {
		t.Fatalf("resolved btime = %v, want none", res.btime)
	}

	// A legacy sidecar that still records the epoch is treated as absent and is
	// rewritten without it by the next metadata update.
	writeFile(t, filepath.Join(rawDir, "legacy.txt"), "x")
	writeSidecar(t, rawDir, "legacy.txt", &sidecarData{
		Version: sidecarSchemaVersion,
		BTime:   "1970-01-01T00:00:00Z",
	})
	res, err = f.resolve(ctx, "legacy.txt", false)
	if err != nil {
		t.Fatalf("resolve(legacy.txt): %v", err)
	}
	if res.hasBTime {
		t.Fatalf("legacy btime = %v, want it ignored", res.btime)
	}
	setmetaForTest(t, f, "legacy.txt", "mode", "0700")
	if sc := readSidecar(t, rawDir, "legacy.txt"); sc.BTime != "" {
		t.Fatalf("legacy sidecar btime = %q, want it dropped", sc.BTime)
	}
}

// store_btime is a write policy: existing sidecar values are still reported
// until an update rewrites the entry without them.
func TestSetMetadataStoreBTimeDisabled(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"store_btime": "false"})

	writeFile(t, filepath.Join(rawDir, "a.txt"), "x")
	setmetaForTest(t, f, "a.txt", "btime", "2026-11-22T08:00:00Z")
	assertNoSidecar(t, rawDir, "a.txt")

	setmetaForTest(t, f, "a.txt", "mode", "0700", "btime", "2026-11-22T08:00:00Z")
	if sc := readSidecar(t, rawDir, "a.txt"); sc.Mode != "0700" || sc.BTime != "" {
		t.Fatalf("sidecar = %+v, want mode 0700 and no btime", sc)
	}
	res, err := f.resolve(ctx, "a.txt", false)
	if err != nil {
		t.Fatalf("resolve(a.txt): %v", err)
	}
	if res.hasBTime {
		t.Fatalf("resolved btime = %v, want none", res.btime)
	}

	writeFile(t, filepath.Join(rawDir, "b.txt"), "x")
	writeSidecar(t, rawDir, "b.txt", &sidecarData{
		Version: sidecarSchemaVersion,
		BTime:   "2026-11-22T08:00:00Z",
	})
	res, err = f.resolve(ctx, "b.txt", false)
	if err != nil {
		t.Fatalf("resolve(b.txt): %v", err)
	}
	if !res.hasBTime {
		t.Fatal("an existing sidecar btime must still be reported")
	}
	setmetaForTest(t, f, "b.txt", "mode", "0700")
	if sc := readSidecar(t, rawDir, "b.txt"); sc.BTime != "" {
		t.Fatalf("b.txt sidecar btime = %q, want it dropped", sc.BTime)
	}
}

func TestBuildSparseSidecarInheritsParentOwner(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, nil)

	writeSidecar(t, rawDir, "proj", &sidecarData{
		Version: sidecarSchemaVersion,
		UID:     uint32Ptr(2001),
		GID:     uint32Ptr(2002),
	})

	// Matching the inherited owner must stay sparse.
	sc := f.buildSparseSidecar(ctx, "proj/f.txt", false, resolvedMeta{
		uid: 2001, hasUID: true,
		gid: 2002, hasGID: true,
	})
	if sc != nil {
		t.Fatalf("expected nil sidecar when matching inherited owner, got %+v", sc)
	}

	// Overriding only the uid must persist only the uid.
	sc = f.buildSparseSidecar(ctx, "proj/f.txt", false, resolvedMeta{
		uid: 3000, hasUID: true,
		gid: 2002, hasGID: true,
	})
	if sc == nil || sc.UID == nil || *sc.UID != 3000 {
		t.Fatalf("expected uid 3000 override, got %+v", sc)
	}
	if sc.GID != nil {
		t.Fatalf("gid must stay inherited, got %+v", sc)
	}
}

func TestDefaultModeInheritsParentMode(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"inherit_parent_mode": "true"})

	// The remote root has no parent: it keeps default_dir_mode, and a file
	// directly below it is that directory's mode masked to 0666.
	if got := f.defaultMode(ctx, "", true); got != 0o755 {
		t.Errorf("root mode = %04o, want 0755", got)
	}
	if got := f.defaultMode(ctx, "top.txt", false); got != 0o644 {
		t.Errorf("top-level file mode = %04o, want 0644", got)
	}

	writeSidecar(t, rawDir, "proj", &sidecarData{Version: sidecarSchemaVersion, Mode: "0750"})
	writeSidecar(t, rawDir, "sg", &sidecarData{Version: sidecarSchemaVersion, Mode: "02755"})

	// A directory's own sidecar is never its own baseline; its children's is.
	if got := f.defaultMode(ctx, "proj", true); got != 0o755 {
		t.Errorf("proj mode = %04o, want the root default 0755", got)
	}
	if got := f.defaultMode(ctx, "proj/f.txt", false); got != 0o640 {
		t.Errorf("proj/f.txt mode = %04o, want 0640", got)
	}
	if got := f.defaultMode(ctx, "proj/sub", true); got != 0o750 {
		t.Errorf("proj/sub mode = %04o, want the parent's 0750", got)
	}
	// Inheritance is transitive: an intermediate directory without its own
	// sidecar passes the nearest recorded mode down.
	if got := f.defaultMode(ctx, "proj/sub/deeper/f.txt", false); got != 0o640 {
		t.Errorf("nested file mode = %04o, want 0640", got)
	}
	// Directories keep setuid/setgid/sticky; files drop them with the execute
	// bits.
	if got := f.defaultMode(ctx, "sg/sub", true); got != 0o2755 {
		t.Errorf("sg/sub mode = %04o, want the parent's 02755", got)
	}
	if got := f.defaultMode(ctx, "sg/f.txt", false); got != 0o644 {
		t.Errorf("sg/f.txt mode = %04o, want 0644", got)
	}

	// Without the option the configured defaults still apply, and with it
	// default_file_mode is never consulted (the chain bottoms out at
	// default_dir_mode).
	off := newTestFs(t, rawDir, nil)
	if got := off.defaultMode(ctx, "proj/f.txt", false); got != 0o644 {
		t.Errorf("option off: proj/f.txt mode = %04o, want 0644", got)
	}
	if got := off.defaultMode(ctx, "sg/sub", true); got != 0o755 {
		t.Errorf("option off: sg/sub mode = %04o, want 0755", got)
	}

	on := newTestFs(t, rawDir, map[string]string{
		"inherit_parent_mode": "true",
		"default_file_mode":   "0600",
		"default_dir_mode":    "0750",
	})
	if got := on.defaultMode(ctx, "top.txt", false); got != 0o640 {
		t.Errorf("default_file_mode must be unused: file mode = %04o, want 0640", got)
	}
	if got := on.defaultMode(ctx, "proj/f.txt", false); got != 0o640 {
		t.Errorf("recorded parent mode = %04o, want 0640", got)
	}
}

func TestBuildSparseSidecarInheritsParentMode(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"inherit_parent_mode": "true"})

	writeSidecar(t, rawDir, "proj", &sidecarData{Version: sidecarSchemaVersion, Mode: "0750"})

	// Matching the inherited mode must stay sparse.
	if sc := f.buildSparseSidecar(ctx, "proj/f.txt", false, resolvedMeta{mode: 0o640, hasMode: true}); sc != nil {
		t.Fatalf("expected nil sidecar for an inherited file mode, got %+v", sc)
	}
	if sc := f.buildSparseSidecar(ctx, "proj/sub", true, resolvedMeta{mode: 0o750, hasMode: true}); sc != nil {
		t.Fatalf("expected nil sidecar for an inherited directory mode, got %+v", sc)
	}

	// A different mode persists only the mode.
	sc := f.buildSparseSidecar(ctx, "proj/f.txt", false, resolvedMeta{mode: 0o600, hasMode: true})
	if sc == nil || sc.Mode != "0600" {
		t.Fatalf("expected mode 0600 override, got %+v", sc)
	}
	if sc.UID != nil || sc.GID != nil {
		t.Fatalf("uid/gid must remain sparse, got %+v", sc)
	}
}

func TestResolveInheritsParentMode(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"inherit_parent_mode": "true"})

	// The parent gains its mode before the child exists, so the child is a
	// genuine sparse entry with no recorded mode of its own.
	if err := os.MkdirAll(filepath.Join(rawDir, "proj"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	setmetaForTest(t, f, "proj", "mode", "0750")
	writeFile(t, filepath.Join(rawDir, "proj", "f.txt"), "hello")

	res, err := f.resolve(ctx, "proj/f.txt", false)
	if err != nil {
		t.Fatalf("resolve(proj/f.txt): %v", err)
	}
	if res.mode != 0o640 || res.hasMode {
		t.Fatalf("proj/f.txt resolved = %04o hasMode=%v, want inherited 0640", res.mode, res.hasMode)
	}
	assertNoSidecar(t, rawDir, "proj/f.txt")

	// A parent chmod freezes the sparse child at the mode it already had: the
	// new directory mode is the default for entries created afterwards.
	setmetaForTest(t, f, "proj", "mode", "0711")
	if sc := readSidecar(t, rawDir, "proj/f.txt"); sc.Mode != "0640" {
		t.Fatalf("proj/f.txt pinned mode = %q, want 0640", sc.Mode)
	}
	res, err = f.resolve(ctx, "proj/f.txt", false)
	if err != nil {
		t.Fatalf("resolve after chmod: %v", err)
	}
	if res.mode != 0o640 || !res.hasMode {
		t.Fatalf("proj/f.txt resolved = %04o hasMode=%v, want the pinned 0640", res.mode, res.hasMode)
	}

	// An entry created after the chmod uses the new mode and stays sparse.
	writeFile(t, filepath.Join(rawDir, "proj", "new.txt"), "hello")
	res, err = f.resolve(ctx, "proj/new.txt", false)
	if err != nil {
		t.Fatalf("resolve(proj/new.txt): %v", err)
	}
	if res.mode != 0o600 || res.hasMode {
		t.Fatalf("proj/new.txt resolved = %04o hasMode=%v, want 0600", res.mode, res.hasMode)
	}
	assertNoSidecar(t, rawDir, "proj/new.txt")

	// The directory itself keeps its own recorded mode.
	res, err = f.resolve(ctx, "proj", true)
	if err != nil {
		t.Fatalf("resolve(proj): %v", err)
	}
	if res.mode != 0o711 || !res.hasMode {
		t.Fatalf("proj resolved = %04o hasMode=%v, want 0711", res.mode, res.hasMode)
	}
}

// A directory chmod must not silently rewrite what is already inside it: the
// direct children are frozen at the attributes they resolved to before the
// change, one level deep, and only entries created afterwards inherit.
func TestChmodDirPinsChildAttrs(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"inherit_parent_mode": "true"})

	if err := os.MkdirAll(filepath.Join(rawDir, "proj"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	setmetaForTest(t, f, "proj", "mode", "0750")

	writeFile(t, filepath.Join(rawDir, "proj", "pinned.txt"), "x")
	writeFile(t, filepath.Join(rawDir, "proj", "own.txt"), "x")
	writeFile(t, filepath.Join(rawDir, "proj", "sub", "deep.txt"), "x")
	setmetaForTest(t, f, "proj/own.txt", "mode", "0700")

	assertNoSidecar(t, rawDir, "proj/pinned.txt")
	assertNoSidecar(t, rawDir, "proj/sub")

	setmetaForTest(t, f, "proj", "mode", "0710")

	// The file is frozen at 0750 & 0666, the subdirectory at 0750 verbatim.
	if sc := readSidecar(t, rawDir, "proj/pinned.txt"); sc.Mode != "0640" {
		t.Fatalf("pinned.txt mode = %q, want 0640", sc.Mode)
	}
	if sc := readSidecar(t, rawDir, "proj/sub"); sc.Mode != "0750" {
		t.Fatalf("sub mode = %q, want 0750", sc.Mode)
	}
	// An entry with its own mode is unaffected.
	if sc := readSidecar(t, rawDir, "proj/own.txt"); sc.Mode != "0700" {
		t.Fatalf("own.txt mode = %q, want its own 0700", sc.Mode)
	}
	// One level is enough: the grandchild derives from the frozen subdirectory
	// mode and keeps 0640 without a sidecar of its own.
	assertNoSidecar(t, rawDir, "proj/sub/deep.txt")
	for remote, want := range map[string]os.FileMode{"proj/pinned.txt": 0o640, "proj/sub": 0o750, "proj/sub/deep.txt": 0o640} {
		res, err := f.resolve(ctx, remote, remote == "proj/sub")
		if err != nil {
			t.Fatalf("resolve(%s): %v", remote, err)
		}
		if res.mode != want {
			t.Fatalf("%s resolved = %04o, want %04o", remote, res.mode, want)
		}
	}

	// Entries created after the chmod use the new mode.
	writeFile(t, filepath.Join(rawDir, "proj", "new.txt"), "x")
	res, err := f.resolve(ctx, "proj/new.txt", false)
	if err != nil {
		t.Fatalf("resolve(proj/new.txt): %v", err)
	}
	if res.mode != 0o600 || res.hasMode {
		t.Fatalf("new.txt resolved = %04o hasMode=%v, want 0600", res.mode, res.hasMode)
	}
	assertNoSidecar(t, rawDir, "proj/new.txt")

	// A metadata update that changes neither mode nor owner pins nothing.
	writeFile(t, filepath.Join(rawDir, "proj", "btime.txt"), "x")
	assertNoSidecar(t, rawDir, "proj/btime.txt")
	setmetaForTest(t, f, "proj", "btime", "2026-01-01T00:00:00Z")
	assertNoSidecar(t, rawDir, "proj/btime.txt")
}

// The same freeze applies to a directory chown when inherit_parent_owner is on.
func TestChownDirPinsChildAttrs(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"inherit_parent_owner": "true"})

	if err := os.MkdirAll(filepath.Join(rawDir, "proj"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	setmetaForTest(t, f, "proj", "uid", "2001", "gid", "2002")
	writeFile(t, filepath.Join(rawDir, "proj", "inherited.txt"), "x")
	writeFile(t, filepath.Join(rawDir, "proj", "own.txt"), "x")
	writeFile(t, filepath.Join(rawDir, "proj", "sub", "deep.txt"), "x")
	setmetaForTest(t, f, "proj/own.txt", "uid", "4004")

	assertNoSidecar(t, rawDir, "proj/inherited.txt")
	assertNoSidecar(t, rawDir, "proj/sub")

	// Handing the directory to another owner must not retarget its content.
	setmetaForTest(t, f, "proj", "uid", "3001", "gid", "3002")

	sc := readSidecar(t, rawDir, "proj/inherited.txt")
	if sc.UID == nil || *sc.UID != 2001 || sc.GID == nil || *sc.GID != 2002 {
		t.Fatalf("inherited.txt sidecar = %+v, want uid/gid 2001/2002", sc)
	}
	sc = readSidecar(t, rawDir, "proj/sub")
	if sc.UID == nil || *sc.UID != 2001 || sc.GID == nil || *sc.GID != 2002 {
		t.Fatalf("sub sidecar = %+v, want uid/gid 2001/2002", sc)
	}
	if sc = readSidecar(t, rawDir, "proj/own.txt"); sc.UID == nil || *sc.UID != 4004 || sc.GID == nil || *sc.GID != 2002 {
		t.Fatalf("own.txt sidecar = %+v, want its own uid 4004 and the frozen gid 2002", sc)
	}
	assertNoSidecar(t, rawDir, "proj/sub/deep.txt")

	res, err := f.resolve(ctx, "proj/sub/deep.txt", false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.uid != 2001 || res.gid != 2002 {
		t.Fatalf("deep.txt resolved uid/gid = %d/%d, want the frozen 2001/2002", res.uid, res.gid)
	}

	// Credentials created afterwards inherit the new directory owner.
	writeFile(t, filepath.Join(rawDir, "proj", "new.txt"), "x")
	res, err = f.resolve(ctx, "proj/new.txt", false)
	if err != nil {
		t.Fatalf("resolve(new.txt): %v", err)
	}
	if res.uid != 3001 || res.gid != 3002 {
		t.Fatalf("new.txt resolved uid/gid = %d/%d, want inherited 3001/3002", res.uid, res.gid)
	}
	assertNoSidecar(t, rawDir, "proj/new.txt")
}

// A directory chmod that makes a child's recorded mode the inherited one turns
// that override into a no-op, so the sidecar must be dropped (invariant 1)
// rather than left behind pinning nothing.
func TestChmodDirDropsRedundantChildSidecar(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"inherit_parent_mode": "true"})

	if err := os.MkdirAll(filepath.Join(rawDir, "proj"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	setmetaForTest(t, f, "proj", "mode", "0750")
	writeFile(t, filepath.Join(rawDir, "proj", "f.txt"), "x")
	setmetaForTest(t, f, "proj/f.txt", "mode", "0644")
	if sc := readSidecar(t, rawDir, "proj/f.txt"); sc.Mode != "0644" {
		t.Fatalf("f.txt sidecar = %+v, want mode 0644", sc)
	}

	// 0755 makes 0644 what f.txt inherits, so its override records nothing.
	setmetaForTest(t, f, "proj", "mode", "0755")
	assertNoSidecar(t, rawDir, "proj/f.txt")

	res, err := f.resolve(ctx, "proj/f.txt", false)
	if err != nil {
		t.Fatalf("resolve(proj/f.txt): %v", err)
	}
	if res.mode != 0o644 || res.hasMode {
		t.Fatalf("f.txt resolved = %04o hasMode=%v, want the inherited 0644", res.mode, res.hasMode)
	}
}

// A child that still records something else keeps its sidecar, but the field
// the new baseline supplies is dropped so it cannot linger redundantly.
func TestChmodDirDropsRedundantModeKeepsBTime(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"inherit_parent_mode": "true"})

	if err := os.MkdirAll(filepath.Join(rawDir, "proj"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	setmetaForTest(t, f, "proj", "mode", "0750")
	writeFile(t, filepath.Join(rawDir, "proj", "kept.txt"), "x")
	setmetaForTest(t, f, "proj/kept.txt", "mode", "0644", "btime", "2026-01-02T03:04:05Z")
	if sc := readSidecar(t, rawDir, "proj/kept.txt"); sc.Mode != "0644" || sc.BTime == "" {
		t.Fatalf("kept.txt sidecar = %+v, want mode 0644 and a btime", sc)
	}

	setmetaForTest(t, f, "proj", "mode", "0755")

	sc := readSidecar(t, rawDir, "proj/kept.txt")
	if sc.Mode != "" {
		t.Fatalf("kept.txt sidecar mode = %q, want it dropped as redundant", sc.Mode)
	}
	if sc.BTime != "2026-01-02T03:04:05Z" {
		t.Fatalf("kept.txt sidecar btime = %q, want it preserved", sc.BTime)
	}
	res, err := f.resolve(ctx, "proj/kept.txt", false)
	if err != nil {
		t.Fatalf("resolve(proj/kept.txt): %v", err)
	}
	if res.mode != 0o644 || res.hasMode {
		t.Fatalf("kept.txt resolved = %04o hasMode=%v, want the inherited 0644", res.mode, res.hasMode)
	}
}

// The same sparseness rule applies to owners: a directory chown that makes a
// child's recorded owner the inherited one leaves nothing to override.
func TestChownDirDropsRedundantChildSidecar(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, nil) // inherit_parent_owner is on by default

	if err := os.MkdirAll(filepath.Join(rawDir, "proj"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	writeFile(t, filepath.Join(rawDir, "proj", "a.txt"), "x")
	setmetaForTest(t, f, "proj/a.txt", "uid", "3001")
	if sc := readSidecar(t, rawDir, "proj/a.txt"); sc.UID == nil || *sc.UID != 3001 {
		t.Fatalf("a.txt sidecar = %+v, want uid 3001", sc)
	}

	setmetaForTest(t, f, "proj", "uid", "3001")
	assertNoSidecar(t, rawDir, "proj/a.txt")

	res, err := f.resolve(ctx, "proj/a.txt", false)
	if err != nil {
		t.Fatalf("resolve(proj/a.txt): %v", err)
	}
	// resolve reports an inherited owner as pinned, so only the value matters.
	if res.uid != 3001 {
		t.Fatalf("a.txt resolved uid = %d, want the inherited 3001", res.uid)
	}
}

func TestSetMetadataIgnoresAtimeCtimeAndReverts(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, nil)
	writeFile(t, filepath.Join(rawDir, "f.txt"), "hello")

	obj, err := f.NewObject(ctx, "f.txt")
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	po, ok := obj.(*posixObject)
	if !ok {
		t.Fatalf("NewObject returned %T, want *posixObject", obj)
	}
	sidecarPath := filepath.Join(rawDir, sidecarRel("f.txt"))

	// atime/ctime must not produce a sidecar.
	if err := po.SetMetadata(ctx, fs.Metadata{
		"atime": "2020-01-01T00:00:00Z",
		"ctime": "2021-01-01T00:00:00Z",
	}); err != nil {
		t.Fatalf("SetMetadata(atime/ctime): %v", err)
	}
	if _, err := os.Stat(sidecarPath); !os.IsNotExist(err) {
		t.Fatalf("atime/ctime must not create a sidecar (stat err=%v)", err)
	}

	// A real override must be persisted sparsely.
	if err := po.SetMetadata(ctx, fs.Metadata{"mode": "0750"}); err != nil {
		t.Fatalf("SetMetadata(mode): %v", err)
	}
	sc := readSidecar(t, rawDir, "f.txt")
	if sc.Mode != "0750" {
		t.Fatalf("sidecar mode = %q, want 0750", sc.Mode)
	}
	if sc.UID != nil || sc.GID != nil {
		t.Fatalf("uid/gid should stay sparse, got %+v", sc)
	}
	meta, err := po.Metadata(ctx)
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if meta["mode"] != "0750" {
		t.Fatalf("resolved mode = %q, want 0750", meta["mode"])
	}

	// Reverting to the default must delete the sidecar.
	if err := po.SetMetadata(ctx, fs.Metadata{"mode": "0644"}); err != nil {
		t.Fatalf("SetMetadata(revert): %v", err)
	}
	if _, err := os.Stat(sidecarPath); !os.IsNotExist(err) {
		t.Fatalf("sidecar must be deleted after reverting mode (stat err=%v)", err)
	}
}

func TestPutRejectsSidecarPath(t *testing.T) {
	ctx := context.Background()
	// The guard must not depend on hide_sidecars: hiding is a display policy,
	// while a payload accepted at a sidecar path would be parsed as metadata for
	// that entry (arbitrary mode/uid/gid) on the next read.
	for _, hide := range []string{"true", "false"} {
		t.Run("hide_sidecars="+hide, func(t *testing.T) {
			rawDir := t.TempDir()
			f := newTestFs(t, rawDir, map[string]string{"hide_sidecars": hide})

			src := object.NewStaticObjectInfo(sidecarRel("x.txt"), time.Now(), 1, true, nil, f.wrapped)
			_, err := f.Put(ctx, strings.NewReader("x"), src)
			if err == nil {
				t.Fatal("expected Put to reject a reserved sidecar path")
			}
			if !strings.Contains(err.Error(), "reserved sidecar path") {
				t.Fatalf("unexpected error: %v", err)
			}
			if _, statErr := os.Stat(filepath.Join(rawDir, sidecarRel("x.txt"))); !os.IsNotExist(statErr) {
				t.Fatalf("sidecar path must not be written (stat err=%v)", statErr)
			}
		})
	}
}

func TestPutRejectsBarePrefixButAllowsLookalike(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"hide_sidecars": "false"})

	// The bare prefix names the remote root's own sidecar (sparse layout) or the
	// directory map (dir layout): both are backend-owned.
	src := object.NewStaticObjectInfo(defaultSidecarPrefix, time.Now(), 1, true, nil, f.wrapped)
	if _, err := f.Put(ctx, strings.NewReader("x"), src); err == nil {
		t.Fatal("expected Put to reject the bare sidecar prefix")
	}

	// A name that merely starts with the same characters is ordinary user data.
	lookalike := defaultSidecarPrefix + "x"
	src = object.NewStaticObjectInfo(lookalike, time.Now(), 3, true, nil, f.wrapped)
	if _, err := f.Put(ctx, strings.NewReader("abc"), src); err != nil {
		t.Fatalf("Put(%q): %v", lookalike, err)
	}
}

func TestListHidesSidecars(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "a.txt"), "hello")
	writeFile(t, filepath.Join(rawDir, sidecarRel("a.txt")), `{"v":1,"mode":"0700"}`)
	writeFile(t, filepath.Join(rawDir, sidecarRel("orphan")), `{"v":1,"mode":"0700"}`)

	f := newTestFs(t, rawDir, nil)

	entries, err := f.List(ctx, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry.Remote()] = true
	}
	if !names["a.txt"] {
		t.Fatalf("List did not return a.txt: %v", names)
	}
	for name := range names {
		if isTestSidecar(name) {
			t.Fatalf("List leaked sidecar %q", name)
		}
	}

	if _, err := f.NewObject(ctx, sidecarRel("a.txt")); !errors.Is(err, fs.ErrorObjectNotFound) {
		t.Fatalf("NewObject on sidecar = %v, want fs.ErrorObjectNotFound", err)
	}
}

func TestListWithHideSidecarsDisabled(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "a.txt"), "hello")
	writeFile(t, filepath.Join(rawDir, sidecarRel("a.txt")), `{"v":1,"mode":"0700"}`)

	f := newTestFs(t, rawDir, map[string]string{"hide_sidecars": "false"})

	entries, err := f.List(ctx, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := false
	for _, entry := range entries {
		if entry.Remote() == sidecarRel("a.txt") {
			found = true
		}
	}
	if !found {
		t.Fatal("sidecar should be listed when hide_sidecars=false")
	}
	if _, err := f.NewObject(ctx, sidecarRel("a.txt")); err != nil {
		t.Fatalf("NewObject on sidecar with hide_sidecars=false: %v", err)
	}
}

func TestFlushAllPendingWritesSidecar(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rawDir, "d"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// A very long debounce proves the sidecar is still in memory until the
	// explicit flush, which is what CleanUp/unmount relies on.
	f := newTestFs(t, rawDir, map[string]string{"writeback_delay": "1h"})
	sidecarPath := filepath.Join(rawDir, sidecarRel("d/x.txt"))

	if err := f.scheduleSidecarUpdate(ctx, "d/x.txt", &sidecarData{
		Version: sidecarSchemaVersion,
		Mode:    "0700",
	}); err != nil {
		t.Fatalf("scheduleSidecarUpdate: %v", err)
	}
	if _, err := os.Stat(sidecarPath); !os.IsNotExist(err) {
		t.Fatalf("sidecar must not be written before flush (stat err=%v)", err)
	}

	if err := f.flushAllPending(ctx); err != nil {
		t.Fatalf("flushAllPending: %v", err)
	}
	if _, err := os.Stat(sidecarPath); err != nil {
		t.Fatalf("sidecar missing after flush: %v", err)
	}
	sc := readSidecar(t, rawDir, "d/x.txt")
	if sc.Mode != "0700" {
		t.Fatalf("sidecar mode = %q, want 0700", sc.Mode)
	}
}

func TestScheduleNilDeletesSidecar(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, nil)
	writeSidecar(t, rawDir, "x.txt", &sidecarData{
		Version: sidecarSchemaVersion,
		Mode:    "0700",
	})

	if err := f.scheduleSidecarUpdate(ctx, "x.txt", nil); err != nil {
		t.Fatalf("scheduleSidecarUpdate(nil): %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, sidecarRel("x.txt"))); !os.IsNotExist(err) {
		t.Fatalf("sidecar must be deleted when scheduling nil (stat err=%v)", err)
	}
}

func TestMoveMovesSidecar(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "f.txt"), "hello")
	writeSidecar(t, rawDir, "f.txt", &sidecarData{
		Version: sidecarSchemaVersion,
		Mode:    "0700",
	})
	f := newTestFs(t, rawDir, nil)

	obj, err := f.NewObject(ctx, "f.txt")
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	if _, err := f.Move(ctx, obj, "g.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, sidecarRel("f.txt"))); !os.IsNotExist(err) {
		t.Fatalf("source sidecar must be moved away (stat err=%v)", err)
	}
	sc := readSidecar(t, rawDir, "g.txt")
	if sc.Mode != "0700" {
		t.Fatalf("destination sidecar mode = %q, want 0700", sc.Mode)
	}
}

// TestMutatorsRejectReservedNames covers every entry point that can name a
// destination object: a payload renamed, copied, moved or created at a sidecar
// path becomes that entry's metadata (`<prefix>.<name>`) or a whole directory's
// map (`<prefix>`), which is a privilege escalation on an --allow-other mount.
// Only `Put` used to be guarded.
func TestMutatorsRejectReservedNames(t *testing.T) {
	ctx := context.Background()
	for _, layout := range []string{layoutSparse, layoutDir} {
		t.Run(layout, func(t *testing.T) {
			rawDir := t.TempDir()
			writeFile(t, filepath.Join(rawDir, "evil.txt"), "forged")
			writeFile(t, filepath.Join(rawDir, "src.txt"), "payload")
			writeFile(t, filepath.Join(rawDir, "dir", "inner.txt"), "x")
			extra := map[string]string{"sidecar_layout": layout}
			f := newTestFs(t, rawDir, extra)

			reserved := sidecarRel("victim.txt")       // <prefix>.<name>
			bare := defaultSidecarPrefix               // <prefix> itself
			staging := defaultSidecarPrefix + ".tmp.x" // <prefix>.tmp.<id>

			for _, dst := range []string{reserved, bare, staging} {
				obj, err := f.NewObject(ctx, "evil.txt")
				if err != nil {
					t.Fatalf("NewObject(evil.txt): %v", err)
				}
				if _, err := f.Move(ctx, obj, dst); err == nil {
					t.Fatalf("Move to %q must be refused", dst)
				}
				src, err := f.NewObject(ctx, "src.txt")
				if err != nil {
					t.Fatalf("NewObject(src.txt): %v", err)
				}
				if _, err := f.Copy(ctx, src, dst); err == nil {
					t.Fatalf("Copy to %q must be refused", dst)
				}
				if err := f.Mkdir(ctx, dst); err == nil {
					t.Fatalf("Mkdir(%q) must be refused", dst)
				}
				if _, err := f.MkdirMetadata(ctx, dst, fs.Metadata{"mode": "0777"}); err == nil {
					t.Fatalf("MkdirMetadata(%q) must be refused", dst)
				}
				if err := f.DirMove(ctx, f, "dir", dst); err == nil {
					t.Fatalf("DirMove to %q must be refused", dst)
				}
			}

			// Nothing must have landed in the reserved namespace.
			for _, name := range []string{reserved, bare, staging} {
				if _, err := os.Stat(filepath.Join(rawDir, name)); !os.IsNotExist(err) {
					t.Fatalf("reserved path %q was created (stat err=%v)", name, err)
				}
			}
			// The original objects are untouched.
			for _, name := range []string{"evil.txt", "src.txt", filepath.Join("dir", "inner.txt")} {
				if _, err := os.Stat(filepath.Join(rawDir, name)); err != nil {
					t.Fatalf("%q must still exist: %v", name, err)
				}
			}
			// A non-reserved destination keeps working.
			obj, err := f.NewObject(ctx, "evil.txt")
			if err != nil {
				t.Fatalf("NewObject(evil.txt): %v", err)
			}
			if _, err := f.Move(ctx, obj, "renamed.txt"); err != nil {
				t.Fatalf("Move to a normal name: %v", err)
			}
			if err := f.Mkdir(ctx, "sub"); err != nil {
				t.Fatalf("Mkdir(sub): %v", err)
			}
		})
	}
}

func TestDirMoveMovesDirectorySidecar(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "d1", "f.txt"), "hello")
	writeSidecar(t, rawDir, "d1", &sidecarData{
		Version: sidecarSchemaVersion,
		UID:     uint32Ptr(2001),
	})
	f := newTestFs(t, rawDir, nil)

	if err := f.DirMove(ctx, f, "d1", "d2"); err != nil {
		t.Fatalf("DirMove: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "d2", "f.txt")); err != nil {
		t.Fatalf("directory content missing after DirMove: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, sidecarRel("d1"))); !os.IsNotExist(err) {
		t.Fatalf("source directory sidecar must be moved away (stat err=%v)", err)
	}
	sc := readSidecar(t, rawDir, "d2")
	if sc.UID == nil || *sc.UID != 2001 {
		t.Fatalf("destination directory sidecar uid = %+v, want 2001", sc.UID)
	}
}

func TestPurgeRemovesSidecars(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "d", "f.txt"), "hello")
	writeSidecar(t, rawDir, "d", &sidecarData{Version: sidecarSchemaVersion, UID: uint32Ptr(2001)})
	writeSidecar(t, rawDir, "d/f.txt", &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"})
	f := newTestFs(t, rawDir, nil)

	err := f.Purge(ctx, "d")
	if errors.Is(err, fs.ErrorCantPurge) {
		t.Skip("wrapped backend does not implement Purge")
	}
	if err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "d")); !os.IsNotExist(err) {
		t.Fatalf("purged directory still exists (stat err=%v)", err)
	}
}

func TestRmdirRemovesDirectorySidecar(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rawDir, "d"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	writeSidecar(t, rawDir, "d", &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"})
	f := newTestFs(t, rawDir, nil)

	if err := f.Rmdir(ctx, "d"); err != nil {
		t.Fatalf("Rmdir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "d")); !os.IsNotExist(err) {
		t.Fatalf("directory still exists (stat err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, sidecarRel("d"))); !os.IsNotExist(err) {
		t.Fatalf("directory sidecar still exists (stat err=%v)", err)
	}
}

func TestNewFsFileRootReturnsParent(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "f.txt"), "hello")

	fsi, err := NewFs(ctx, "test", "f.txt", testConfig(rawDir, nil))
	if !errors.Is(err, fs.ErrorIsFile) {
		t.Fatalf("NewFs(file root) error = %v, want fs.ErrorIsFile", err)
	}
	f, ok := fsi.(*Fs)
	if !ok {
		t.Fatalf("NewFs returned %T, want *Fs", fsi)
	}
	if f.Root() != "" {
		t.Fatalf("Root() = %q, want parent root %q", f.Root(), "")
	}
	if f.wrapped.Root() != rawDir {
		t.Fatalf("wrapped Root() = %q, want %q", f.wrapped.Root(), rawDir)
	}
	if _, err := f.NewObject(ctx, "f.txt"); err != nil {
		t.Fatalf("NewObject(f.txt) on parent-rooted fs: %v", err)
	}
}

func TestSubpathInheritsOwnerFromSidecarOutsideRoot(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "proj", "inh.txt"), "hello")
	writeSidecar(t, rawDir, "proj", &sidecarData{
		Version: sidecarSchemaVersion,
		UID:     uint32Ptr(2001),
		GID:     uint32Ptr(2002),
	})
	f := newTestFsAt(t, rawDir, "proj", nil)

	res, err := f.resolve(ctx, "inh.txt", false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !res.hasUID || res.uid != 2001 {
		t.Fatalf("inherited uid = %v (has=%v), want 2001", res.uid, res.hasUID)
	}
	if !res.hasGID || res.gid != 2002 {
		t.Fatalf("inherited gid = %v (has=%v), want 2002", res.gid, res.hasGID)
	}
}

func TestRmdirAtRootRemovesSidecarOutsideRoot(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rawDir, "d"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	writeSidecar(t, rawDir, "d", &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"})
	f := newTestFsAt(t, rawDir, "d", nil)

	if err := f.Rmdir(ctx, ""); err != nil {
		t.Fatalf("Rmdir(root): %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "d")); !os.IsNotExist(err) {
		t.Fatalf("root directory still exists (stat err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, sidecarRel("d"))); !os.IsNotExist(err) {
		t.Fatalf("root directory sidecar still exists (stat err=%v)", err)
	}
}

func TestCacheMaxEntriesIsEnforced(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{
		"cache_ttl":         "5m",
		"cache_max_entries": "8",
		"cache_max_size":    "0",
	})

	for i := 0; i < 100; i++ {
		if _, err := f.getSidecarAbs(ctx, fmt.Sprintf("dir%02d/file%03d.txt", i%5, i)); err != nil {
			t.Fatalf("getSidecarAbs(%d): %v", i, err)
		}
	}

	f.mu.Lock()
	entries, lruLen := len(f.cache), f.cacheLRU.Len()
	f.mu.Unlock()
	if entries > 8 {
		t.Fatalf("cache holds %d entries, want <= 8", entries)
	}
	if entries != lruLen {
		t.Fatalf("cache map has %d entries but LRU list has %d", entries, lruLen)
	}
	assertCacheConsistent(t, f)
}

func TestCacheKeepsRecentlyUsedEntries(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{
		"cache_ttl":         "5m",
		"cache_max_entries": "3",
		"cache_max_size":    "0",
	})
	mode := func(s string) *sidecarData { return &sidecarData{Version: sidecarSchemaVersion, Mode: s} }

	f.putCache("hot.txt", mode("0700"))
	f.putCache("a.txt", mode("0701"))
	f.putCache("b.txt", mode("0702"))
	// Re-reading the hot entry must protect it from the next eviction.
	if _, err := f.getSidecarAbs(ctx, "hot.txt"); err != nil {
		t.Fatalf("getSidecarAbs(hot.txt): %v", err)
	}
	f.putCache("c.txt", mode("0703"))

	f.mu.Lock()
	_, hotOK := f.cache["hot.txt"]
	_, aOK := f.cache["a.txt"]
	_, bOK := f.cache["b.txt"]
	_, cOK := f.cache["c.txt"]
	f.mu.Unlock()
	if !hotOK {
		t.Fatal("recently used entry hot.txt was evicted")
	}
	if aOK {
		t.Fatal("least recently used entry a.txt should have been evicted")
	}
	if !bOK || !cOK {
		t.Fatal("expected b.txt and c.txt to remain cached")
	}
	assertCacheConsistent(t, f)
}

// cachedRemotes reports which of remotes currently hold a cache entry.
func cachedRemotes(t *testing.T, f *Fs, remotes ...string) map[string]bool {
	t.Helper()
	out := make(map[string]bool, len(remotes))
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, remote := range remotes {
		_, ok := f.cache[remote]
		out[remote] = ok
	}
	return out
}

// TestChangeNotifyInvalidatesWhatChanged pins the scoping of change
// notifications: a payload write must not walk the whole cache for a subtree it
// cannot change, while a metadata sidecar write must.
func TestChangeNotifyInvalidatesWhatChanged(t *testing.T) {
	f := newTestFs(t, t.TempDir(), map[string]string{"cache_ttl": "5m"})
	mode := func(s string) *sidecarData { return &sidecarData{Version: sidecarSchemaVersion, Mode: s} }
	prime := func() {
		f.putCache("d", mode("0755"))
		f.putCache("d/a.txt", mode("0600"))
		f.putCache("d/sub/b.txt", mode("0601"))
		f.putCache("e/c.txt", mode("0602"))
	}
	all := []string{"d", "d/a.txt", "d/sub/b.txt", "e/c.txt"}

	// A payload change drops only that entry: a write never alters a resolved
	// POSIX attribute of anything below it.
	prime()
	f.invalidateChangeAbs("d/a.txt", fs.EntryObject)
	got := cachedRemotes(t, f, all...)
	if got["d/a.txt"] {
		t.Fatal("payload change kept the changed entry cached")
	}
	for _, keep := range []string{"d", "d/sub/b.txt", "e/c.txt"} {
		if !got[keep] {
			t.Fatalf("payload change of d/a.txt dropped %q", keep)
		}
	}

	// A directory event changes the inheritance baseline of everything below it.
	prime()
	f.invalidateChangeAbs("d", fs.EntryDirectory)
	got = cachedRemotes(t, f, all...)
	for _, gone := range []string{"d", "d/a.txt", "d/sub/b.txt"} {
		if got[gone] {
			t.Fatalf("directory change kept %q cached", gone)
		}
	}
	if !got["e/c.txt"] {
		t.Fatal("directory change of d dropped the sibling subtree e")
	}

	// A directory sidecar is a metadata write: the entry and its subtree go.
	prime()
	f.invalidateChangeAbs(".posixmeta.d", fs.EntryObject)
	got = cachedRemotes(t, f, all...)
	for _, gone := range []string{"d", "d/a.txt", "d/sub/b.txt"} {
		if got[gone] {
			t.Fatalf("sidecar change kept %q cached", gone)
		}
	}
	if !got["e/c.txt"] {
		t.Fatal("sidecar change of d dropped the sibling subtree e")
	}

	// The base root's own sidecar has no entry name to map to.
	prime()
	f.invalidateChangeAbs(defaultSidecarPrefix, fs.EntryObject)
	got = cachedRemotes(t, f, all...)
	for _, gone := range all {
		if got[gone] {
			t.Fatalf("root sidecar change kept %q cached", gone)
		}
	}
	assertCacheConsistent(t, f)
}

func TestCacheDropsExpiredEntriesOnAccess(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeSidecar(t, rawDir, "e.txt", &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"})
	f := newTestFs(t, rawDir, map[string]string{
		"cache_ttl":         "5ms",
		"cache_max_entries": "0",
		"cache_max_size":    "0",
	})

	if _, err := f.getSidecarAbs(ctx, "e.txt"); err != nil {
		t.Fatalf("getSidecarAbs: %v", err)
	}
	if err := os.Remove(filepath.Join(rawDir, sidecarRel("e.txt"))); err != nil {
		t.Fatalf("Remove sidecar: %v", err)
	}
	time.Sleep(25 * time.Millisecond)

	sc, err := f.getSidecarAbs(ctx, "e.txt")
	if err != nil {
		t.Fatalf("getSidecarAbs after expiry: %v", err)
	}
	if sc != nil {
		t.Fatalf("expired cache entry was served: %+v", sc)
	}

	f.mu.Lock()
	entries, bytes, lruLen := len(f.cache), f.cacheBytes, f.cacheLRU.Len()
	f.mu.Unlock()
	if entries != 1 || lruLen != 1 {
		t.Fatalf("expired entry was not replaced: entries=%d lru=%d", entries, lruLen)
	}
	want := cacheEntrySize("e.txt", nil)
	if bytes != want {
		t.Fatalf("cacheBytes = %d, want %d", bytes, want)
	}
	assertCacheConsistent(t, f)
}

func TestCacheByteBudget(t *testing.T) {
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{
		"cache_ttl":         "5m",
		"cache_max_entries": "0",
		"cache_max_size":    "2k",
	})
	target := strings.Repeat("t", 1500)
	for i := 0; i < 10; i++ {
		f.putCache(fmt.Sprintf("link%02d", i), &sidecarData{Version: sidecarSchemaVersion, Symlink: target})
	}

	f.mu.Lock()
	entries, bytes := len(f.cache), f.cacheBytes
	f.mu.Unlock()
	if bytes > 2048 {
		t.Fatalf("cacheBytes = %d, want <= 2048", bytes)
	}
	if entries == 0 {
		t.Fatal("byte budget evicted every entry, including the one just inserted")
	}
	assertCacheConsistent(t, f)
}

func TestPurgeAtRootRemovesSidecarOutsideRoot(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "d", "f.txt"), "hello")
	writeSidecar(t, rawDir, "d", &sidecarData{Version: sidecarSchemaVersion, UID: uint32Ptr(2001)})
	f := newTestFsAt(t, rawDir, "d", nil)

	err := f.Purge(ctx, "")
	if errors.Is(err, fs.ErrorCantPurge) {
		t.Skip("wrapped backend cannot purge its own root")
	}
	if err != nil {
		t.Fatalf("Purge(root): %v", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, "d")); !os.IsNotExist(err) {
		t.Fatalf("root directory still exists (stat err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(rawDir, sidecarRel("d"))); !os.IsNotExist(err) {
		t.Fatalf("root directory sidecar still exists (stat err=%v)", err)
	}
}

// assertCacheConsistent verifies that the cache map, LRU list and byte counter
// agree, which is what makes eviction and invalidation safe.
func assertCacheConsistent(t *testing.T, f *Fs) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cache) != f.cacheLRU.Len() {
		t.Fatalf("cache map has %d entries but LRU list has %d", len(f.cache), f.cacheLRU.Len())
	}
	var recomputed int64
	for key, ce := range f.cache {
		if ce.elem == nil {
			t.Fatalf("cache entry %q has no LRU element", key)
		}
		if got, _ := ce.elem.Value.(string); got != key {
			t.Fatalf("cache entry %q is linked to LRU item %q", key, got)
		}
		recomputed += ce.size
	}
	if recomputed != f.cacheBytes {
		t.Fatalf("cacheBytes = %d, want %d", f.cacheBytes, recomputed)
	}
}

func TestCacheInvalidatePrefixFreesBudget(t *testing.T) {
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{
		"cache_ttl":         "5m",
		"cache_max_entries": "0",
		"cache_max_size":    "0",
	})
	f.putCache("d/a.txt", &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"})
	f.putCache("d/b.txt", &sidecarData{Version: sidecarSchemaVersion, Mode: "0701"})
	f.putCache("e/c.txt", &sidecarData{Version: sidecarSchemaVersion, Mode: "0702"})

	f.invalidatePrefix("d")
	f.mu.Lock()
	entries, bytes, lruLen := len(f.cache), f.cacheBytes, f.cacheLRU.Len()
	f.mu.Unlock()
	if entries != 1 || lruLen != 1 {
		t.Fatalf("after invalidatePrefix(d): entries=%d lru=%d, want 1", entries, lruLen)
	}
	if want := cacheEntrySize("e/c.txt", &sidecarData{Version: sidecarSchemaVersion, Mode: "0702"}); bytes != want {
		t.Fatalf("cacheBytes = %d, want %d", bytes, want)
	}
	assertCacheConsistent(t, f)

	f.invalidatePrefix("")
	f.mu.Lock()
	entries, bytes, lruLen = len(f.cache), f.cacheBytes, f.cacheLRU.Len()
	f.mu.Unlock()
	if entries != 0 || lruLen != 0 || bytes != 0 {
		t.Fatalf("after root invalidate: entries=%d lru=%d bytes=%d, want all zero", entries, lruLen, bytes)
	}
}

func TestCacheUnlimitedWhenZero(t *testing.T) {
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{
		"cache_ttl":         "5m",
		"cache_max_entries": "0",
		"cache_max_size":    "0",
	})
	for i := 0; i < 200; i++ {
		f.putCache(fmt.Sprintf("f%03d", i), &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"})
	}
	f.mu.Lock()
	entries := len(f.cache)
	f.mu.Unlock()
	if entries != 200 {
		t.Fatalf("unbounded cache holds %d entries, want 200", entries)
	}
	assertCacheConsistent(t, f)
}

func TestCacheStatsCommand(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{
		"cache_ttl":         "5m",
		"cache_max_entries": "4",
		"cache_max_size":    "1M",
	})
	f.putCache("a.txt", &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"})
	if _, err := f.getSidecarAbs(ctx, "a.txt"); err != nil {
		t.Fatalf("getSidecarAbs: %v", err)
	}

	res, err := f.Command(ctx, "cachestats", nil, nil)
	if err != nil {
		t.Fatalf("Command(cachestats): %v", err)
	}
	stats, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("Command(cachestats) returned %T, want map[string]any", res)
	}
	for _, key := range []string{"entries", "bytes", "max_entries", "max_bytes", "hits", "misses", "evictions", "ttl", "pending_writes"} {
		if _, ok := stats[key]; !ok {
			t.Fatalf("cachestats missing %q key: %#v", key, stats)
		}
	}
	if got := stats["entries"]; got != 1 {
		t.Fatalf("cachestats entries = %v, want 1", got)
	}
	if got := stats["hits"]; got != uint64(1) {
		t.Fatalf("cachestats hits = %v, want 1", got)
	}
	if got := stats["max_entries"]; got != 4 {
		t.Fatalf("cachestats max_entries = %v, want 4", got)
	}
}

func TestCacheConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{
		"cache_ttl":         "5m",
		"cache_max_entries": "16",
		"cache_max_size":    "8k",
	})

	const workers = 8
	const iterations = 200
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				key := fmt.Sprintf("d%d/f%d.txt", w, i%32)
				switch i % 4 {
				case 0:
					f.putCache(key, &sidecarData{Version: sidecarSchemaVersion, Mode: "0700"})
				case 1:
					if _, err := f.getSidecarAbs(ctx, key); err != nil {
						t.Errorf("getSidecarAbs(%q): %v", key, err)
						return
					}
				case 2:
					f.invalidateCacheAbs(key)
				case 3:
					f.invalidatePrefix(fmt.Sprintf("d%d", w))
				}
			}
		}(w)
	}
	wg.Wait()

	f.mu.Lock()
	entries := len(f.cache)
	bytes := f.cacheBytes
	f.mu.Unlock()
	if entries > 16 {
		t.Fatalf("cache holds %d entries after concurrent access, want <= 16", entries)
	}
	if bytes > 8192+2048 {
		t.Fatalf("cacheBytes = %d after concurrent access, want <= 10240", bytes)
	}
	assertCacheConsistent(t, f)
}

// --- Regression tests for review findings -----------------------------------

// The base root's own sparse sidecar is the bare prefix stored inside it. The
// layout-mismatch check must exempt exactly that path: it used to compare
// against the root's own path, so `rclone backend setmeta pm: -o uid=...` made
// every later List/ListR fail and the mount unusable.
func TestListRootWithOwnSidecar(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "a.txt"), "hello")
	writeFile(t, filepath.Join(rawDir, defaultSidecarPrefix), `{"v":1,"uid":"2001","gid":"2002"}`)

	f := newTestFs(t, rawDir, nil)

	entries, err := f.List(ctx, "")
	if err != nil {
		t.Fatalf("List of a root with its own sidecar: %v", err)
	}
	for _, entry := range entries {
		if entry.Remote() == defaultSidecarPrefix {
			t.Fatal("root sidecar leaked into the listing")
		}
	}
	noop := func(fs.DirEntries) error { return nil }
	if err := f.ListR(ctx, "", noop); err != nil {
		t.Fatalf("ListR of a root with its own sidecar: %v", err)
	}

	// The same failure is what `rclone backend setmeta pm: -o uid=...` triggers:
	// the root's attributes land in the bare prefix inside the remote root.
	res, err := f.Command(ctx, "setmeta", []string{""}, map[string]string{"uid": "2001", "gid": "2002"})
	if err != nil {
		t.Fatalf("setmeta on the root: %v", err)
	}
	rootMeta, ok := res.(fs.Metadata)
	if !ok {
		t.Fatalf("setmeta returned %T, want fs.Metadata", res)
	}
	if rootMeta["uid"] != "2001" || rootMeta["gid"] != "2002" {
		t.Fatalf("root metadata = %v, want uid=2001 gid=2002", rootMeta)
	}
	if _, err := os.Stat(filepath.Join(rawDir, defaultSidecarPrefix)); err != nil {
		t.Fatalf("root sidecar missing: %v", err)
	}
	if _, err := f.List(ctx, ""); err != nil {
		t.Fatalf("List after setmeta on the root: %v", err)
	}
	if err := f.ListR(ctx, "", noop); err != nil {
		t.Fatalf("ListR after setmeta on the root: %v", err)
	}
}

// A subpath Fs keeps its own attributes outside the subtree it describes, so the
// listing of its contents must stay unaffected by that sidecar.
func TestListSubpathRootWithSidecarOutside(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "d", "a.txt"), "hello")
	writeFile(t, filepath.Join(rawDir, sidecarRel("d")), `{"v":1,"mode":"0750"}`)

	f := newTestFsAt(t, rawDir, "d", nil)
	if _, err := f.List(ctx, ""); err != nil {
		t.Fatalf("List of a subpath root: %v", err)
	}
	if err := f.ListR(ctx, "", func(fs.DirEntries) error { return nil }); err != nil {
		t.Fatalf("ListR of a subpath root: %v", err)
	}
}

// Only the root's own sidecar may be a bare prefix: the same name inside a
// subdirectory is a dir-layout map and must be reported as a mismatch.
func TestListRejectsBarePrefixInSubdirectory(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "d", "a.txt"), "hello")
	writeFile(t, filepath.Join(rawDir, "d", defaultSidecarPrefix), `{"v":2}`)

	f := newTestFs(t, rawDir, nil)
	if _, err := f.List(ctx, "d"); err == nil {
		t.Fatal("a bare prefix inside a subdirectory must be reported as a layout mismatch")
	}
}

// runParallel must never release a worker slot it did not acquire: the flush
// paths used to spawn a goroutine on the ctx.Done() branch without a token,
// which left wg.Wait() blocked forever (and with it the atexit flush).
func TestRunParallelDoesNotDeadlockOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	busy := make(chan struct{})
	var once sync.Once

	fn := func(ctx context.Context, item string) error {
		once.Do(func() { close(busy) })
		<-release
		return errors.New("injected write failure")
	}

	done := make(chan error, 1)
	go func() {
		done <- runParallel(ctx, []string{"a", "b", "c", "d", "e"}, 1, fn)
	}()

	<-busy   // the single worker holds the only slot
	cancel() // no further slot may be handed out
	close(release)

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("runParallel must report the injected failure or ctx.Err()")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runParallel deadlocked after the context was cancelled")
	}
}

// A cancelled context must make the flush return, not hang: CleanUp, Shutdown
// and the atexit handler all call it.
func TestFlushAllPendingWithCancelledContext(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{"writeback_delay": "1h"})
	for i := 0; i < 8; i++ {
		if err := f.scheduleSidecarUpdate(ctx, fmt.Sprintf("d/f%d.txt", i), &sidecarData{
			Version: sidecarSchemaVersion,
			Mode:    "0700",
		}); err != nil {
			t.Fatalf("scheduleSidecarUpdate: %v", err)
		}
	}

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- f.flushAllPending(cctx) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("flushAllPending with a cancelled context must report an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("flushAllPending deadlocked on a cancelled context")
	}
}

// "" is the cache key of the base root entry, not a "no victim" sentinel: the
// eviction must be able to pick it, otherwise the cache stays over its caps
// while every ancestor walk keeps that entry warm.
func TestCacheEvictsRootEntryWhenItIsLRU(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	f := newTestFs(t, rawDir, map[string]string{
		"cache_ttl":         "5m",
		"cache_max_entries": "2",
		"cache_max_size":    "0",
	})

	if _, err := f.getSidecarAbs(ctx, ""); err != nil {
		t.Fatalf("getSidecarAbs(root): %v", err)
	}
	for _, remote := range []string{"d/a.txt", "d/b.txt"} {
		if _, err := f.getSidecarAbs(ctx, remote); err != nil {
			t.Fatalf("getSidecarAbs(%q): %v", remote, err)
		}
	}

	f.mu.Lock()
	_, rootCached := f.cache[""]
	entries := len(f.cache)
	f.mu.Unlock()
	if rootCached {
		t.Fatal("the base root entry must be evictable")
	}
	if entries > 2 {
		t.Fatalf("cache holds %d entries, want <= 2", entries)
	}
	assertCacheConsistent(t, f)
}

// A queued child update must survive an Rmdir that cannot remove the directory:
// cancelling it would lose metadata of entries that still exist.
func TestRmdirKeepsPendingUpdatesWhenDirNotEmpty(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "d", "x.txt"), "hello")
	f := newTestFs(t, rawDir, map[string]string{"writeback_delay": "1h"})
	sidecarPath := filepath.Join(rawDir, sidecarRel("d/x.txt"))

	obj, err := f.NewObject(ctx, "d/x.txt")
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	if err := obj.(fs.SetMetadataer).SetMetadata(ctx, fs.Metadata{"mode": "0700"}); err != nil {
		t.Fatalf("SetMetadata: %v", err)
	}
	if _, err := os.Stat(sidecarPath); !os.IsNotExist(err) {
		t.Fatalf("sidecar must still be queued before Rmdir (stat err=%v)", err)
	}

	if err := f.Rmdir(ctx, "d"); err == nil {
		t.Fatal("Rmdir of a non-empty directory must fail")
	}
	if _, err := os.Stat(sidecarPath); err != nil {
		t.Fatalf("queued metadata must be persisted before the failed Rmdir: %v", err)
	}
	if sc := readSidecar(t, rawDir, "d/x.txt"); sc.Mode != "0700" {
		t.Fatalf("sidecar mode = %q, want 0700", sc.Mode)
	}

	// Once the directory is really empty the Rmdir succeeds and takes the
	// sidecars with it.
	if err := obj.Remove(ctx); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := f.Rmdir(ctx, "d"); err != nil {
		t.Fatalf("Rmdir after Remove: %v", err)
	}
	if _, err := os.Stat(sidecarPath); !os.IsNotExist(err) {
		t.Fatalf("sidecar must be gone with its entry (stat err=%v)", err)
	}
}

// The prefix becomes real object names, so anything that is not a single plain
// path component must be refused at startup.
func TestNewFsRejectsInvalidSidecarPrefix(t *testing.T) {
	rawDir := t.TempDir()
	for _, prefix := range []string{".", "..", "a/b", " .hidden", ".hidden ", "a\x00b"} {
		if _, err := NewFs(context.Background(), "test", "", testConfig(rawDir, map[string]string{
			"sidecar_prefix": prefix,
		})); err == nil {
			t.Fatalf("NewFs accepted sidecar_prefix %q", prefix)
		}
	}
	if _, err := NewFs(context.Background(), "test", "", testConfig(rawDir, map[string]string{
		"sidecar_prefix": ".hidden",
	})); err != nil {
		t.Fatalf("NewFs rejected a valid sidecar_prefix: %v", err)
	}
}

// TestSyncWritebackDoesNotCacheFailedWrite pins that a failed synchronous
// metadata write does not leave the optimistic cache entry behind: nothing
// retries on that path, so the cached value would be a lie the mount reports
// until cache_ttl expires while the remote has no sidecar at all.
func TestSyncWritebackDoesNotCacheFailedWrite(t *testing.T) {
	ctx := context.Background()
	rawDir := t.TempDir()
	writeFile(t, filepath.Join(rawDir, "f.txt"), "x")
	// writeback_delay=0 (the test default) makes the write synchronous; a
	// non-zero cache_ttl is what makes the optimistic entry observable.
	f := newTestFs(t, rawDir, map[string]string{"cache_ttl": "5m"})
	f.base = failingPutFs{Fs: f.base, match: func(remote string) bool {
		return strings.HasPrefix(filepath.Base(remote), defaultSidecarPrefix)
	}}

	if _, err := f.Command(ctx, "setmeta", []string{"f.txt"}, map[string]string{"mode": "0700"}); err == nil {
		t.Fatal("setmeta must report the failed sidecar write")
	}
	if _, err := os.Stat(filepath.Join(rawDir, sidecarRel("f.txt"))); !os.IsNotExist(err) {
		t.Fatalf("the sidecar must not exist after a failed write (stat err=%v)", err)
	}
	if meta := metadataForTest(t, f, "f.txt"); meta["mode"] != "0644" {
		t.Fatalf("metadata = %v, want the default mode: the failed write must not be cached", meta)
	}
}
