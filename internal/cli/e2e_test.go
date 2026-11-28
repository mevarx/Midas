package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mevarx/Midas/internal/manifest"
	"github.com/mevarx/Midas/internal/mover"
	"github.com/mevarx/Midas/internal/platform"
)

// runCLI executes one Midas invocation through the real RunContext entry
// point, exactly as the midas binary would. Output goes to the test log on
// failure.
func runCLI(t *testing.T, args ...string) int {
	t.Helper()
	code := RunContext(args, context.Background())
	t.Logf("midas %v -> exit %d", args, code)
	return code
}

// sandboxHomeEnv points every home-ish environment variable that builtin app
// definitions can expand at its own scratch directory, so a test that moves
// data can never resolve a builtin target to the real user profile. Any test
// that invokes move-like commands against builtin definitions MUST call this
// first: without it, `move --all` walks every app on the real machine.
func sandboxHomeEnv(t *testing.T, root string) {
	t.Helper()
	perVar := []string{
		"APPDATA", "LOCALAPPDATA",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
		"AMP_HOME", "CLAUDE_CONFIG_DIR", "CLINE_DIR", "CODEX_HOME",
		"CONTINUE_GLOBAL_DIR", "COPILOT_CACHE_HOME", "COPILOT_HOME",
		"CRUSH_CACHE_DIR", "CRUSH_GLOBAL_CONFIG", "CRUSH_GLOBAL_DATA",
		"CURSOR_DATA_DIR", "HERMES_HOME", "QWEN_HOME",
	}
	home := filepath.Join(root, "home")
	for _, name := range perVar {
		// Inside the home: target validation refuses paths outside it.
		t.Setenv(name, filepath.Join(home, "sandbox", strings.ToLower(name)))
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// unprotectForCleanup restores write permission on everything under root
// before t.TempDir removes it. Protected backup sets keep owner-write
// disabled (0500 directories, 0400 files), which makes the TempDir RemoveAll
// fail with "permission denied" on Unix. Cleanup functions run
// last-in-first-out, so registering this after t.TempDir runs before the
// TempDir cleanup.
func unprotectForCleanup(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info == nil {
				return nil // best effort: the tree is going away anyway
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				return nil // leave links and specials alone
			}
			if info.Mode().Perm()&0o200 != 0 {
				return nil // already writable
			}
			if info.IsDir() {
				_ = os.Chmod(path, 0o700)
			} else {
				_ = os.Chmod(path, 0o600)
			}
			return nil
		})
	})
}

// TestEndToEndMoveStatusRestoreThroughRunContext covers the primary user
// pipeline at the CLI level: init a vault, move a real app target, verify the
// link and manifest, read status, then restore everything back. The codex
// definition is used because CODEX_HOME redirects its target into the test
// fixture and its process detection cannot match a test runner.
func TestEndToEndMoveStatusRestoreThroughRunContext(t *testing.T) {
	root := t.TempDir()
	unprotectForCleanup(t, root)
	// A config path that does not exist: Load falls back to defaults, so the
	// test never reads the developer's or runner's real Midas config.
	t.Setenv("MIDAS_CONFIG", filepath.Join(root, "no-such-config.toml"))
	sandboxHomeEnv(t, root)
	source := os.Getenv("CODEX_HOME")
	vault := filepath.Join(root, "vault")

	fixture := map[string]string{
		"config.toml":       "model = \"o4-mini\"",
		"auth.json":         "{\"token\":\"secret\"}",
		"prompts/review.md": "review the diff",
		"sessions/log":      "session transcript",
	}
	writeFixture := func() {
		t.Helper()
		for name, content := range fixture {
			p := filepath.Join(source, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertFixture := func(what string) {
		t.Helper()
		for name, want := range fixture {
			got, err := os.ReadFile(filepath.Join(source, filepath.FromSlash(name)))
			if err != nil || string(got) != want {
				t.Fatalf("%s: fixture file %s is %q, %v; want %q", what, name, got, err, want)
			}
		}
	}

	writeFixture()
	if code := runCLI(t, "--vault", vault, "--yes", "init"); code != ExitOK {
		t.Fatalf("init exited %d, want %d", code, ExitOK)
	}
	if code := runCLI(t, "--vault", vault, "--yes", "move", "codex"); code != ExitOK {
		t.Fatalf("move exited %d, want %d", code, ExitOK)
	}

	// The move committed: the original path is a healthy link into the vault
	// and the whole tree is reachable through it.
	if ok, detail := mover.HealthCheck(source, filepath.Join(vault, "apps", "codex", "data")); !ok {
		t.Fatalf("move left an unhealthy link: %s", detail)
	}
	assertFixture("after move")
	if mover.JournalExists(vault, "codex", "data") {
		t.Fatal("completed move left a journal")
	}
	m, err := manifest.Load(vault)
	if err != nil {
		t.Fatal(err)
	}
	if idx, entry := m.Find("codex", "data"); idx < 0 || entry.OriginalPath != source {
		t.Fatalf("manifest after move = %+v (idx %d); want a codex/data entry", entry, idx)
	}

	if code := runCLI(t, "--vault", vault, "status"); code != ExitOK {
		t.Fatalf("status exited %d, want %d", code, ExitOK)
	}

	if code := runCLI(t, "--vault", vault, "--yes", "restore", "codex"); code != ExitOK {
		t.Fatalf("restore exited %d, want %d", code, ExitOK)
	}

	// The restore reversed the move: real directory back at the original
	// path, vault copy gone, manifest and journal clean.
	assertRealDirectoryCLI(t, source)
	assertFixture("after restore")
	if mover.PathExists(filepath.Join(vault, "apps", "codex", "data")) {
		t.Fatal("restore left the vault copy behind")
	}
	m, err = manifest.Load(vault)
	if err != nil {
		t.Fatal(err)
	}
	if idx, _ := m.Find("codex", "data"); idx >= 0 {
		t.Fatal("restore left a manifest entry")
	}
	if mover.JournalExists(vault, "codex", "data") {
		t.Fatal("restore left a journal")
	}
}

func assertRealDirectoryCLI(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		if _, isLink, lerr := platform.Current().ReadLink(path); lerr == nil && isLink {
			t.Fatalf("%s is still a link after restore", path)
		}
		t.Fatalf("%s is not a real directory: %v, %v", path, info, err)
	}
}

// TestMoveHelpAndBatchAll pins the CLI surface fixes: per-command --help
// exits 0 with a usage line, and move --all moves every movable app without
// requiring each app to be named.
func TestMoveHelpAndBatchAll(t *testing.T) {
	root := t.TempDir()
	unprotectForCleanup(t, root)
	t.Setenv("MIDAS_CONFIG", filepath.Join(root, "no-such-config.toml"))
	sandboxHomeEnv(t, root)
	source := os.Getenv("CODEX_HOME")
	vault := filepath.Join(root, "vault")
	if err := os.MkdirAll(filepath.Join(source, "prompts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "config.toml"), []byte("model = \"o4-mini\""), 0o600); err != nil {
		t.Fatal(err)
	}

	// --help prints usage and exits 0 instead of flag's raw dump and error.
	if code := runCLI(t, "move", "--help"); code != ExitOK {
		t.Fatalf("move --help exited %d, want %d", code, ExitOK)
	}
	if code := runCLI(t, "status", "--help"); code != ExitOK {
		t.Fatalf("status --help exited %d, want %d", code, ExitOK)
	}

	// --all rejects a positional app.
	if code := runCLI(t, "--vault", vault, "--yes", "move", "--all", "codex"); code != ExitUsage {
		t.Fatalf("move --all <app> exited %d, want %d", code, ExitUsage)
	}

	if code := runCLI(t, "--vault", vault, "--yes", "init"); code != ExitOK {
		t.Fatalf("init exited %d, want %d", code, ExitOK)
	}
	if code := runCLI(t, "--vault", vault, "--yes", "move", "--all"); code != ExitOK {
		t.Fatalf("move --all exited %d, want %d", code, ExitOK)
	}
	if ok, detail := mover.HealthCheck(source, filepath.Join(vault, "apps", "codex", "data")); !ok {
		t.Fatalf("move --all left an unhealthy link: %s", detail)
	}

	// status accepts an app filter and rejects an unknown app.
	if code := runCLI(t, "--vault", vault, "status", "codex"); code != ExitOK {
		t.Fatalf("status codex exited %d, want %d", code, ExitOK)
	}
	if code := runCLI(t, "--vault", vault, "status", "no-such-app"); code != ExitUsage {
		t.Fatalf("status with an unknown app exited %d, want %d", code, ExitUsage)
	}
	if code := runCLI(t, "--vault", vault, "doctor", "codex"); code != ExitOK {
		t.Fatalf("doctor codex exited %d, want %d", code, ExitOK)
	}
}
