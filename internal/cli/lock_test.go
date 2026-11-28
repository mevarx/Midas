package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mevarx/Midas/internal/apps"
	"github.com/mevarx/Midas/internal/config"
	"github.com/mevarx/Midas/internal/mover"
	"github.com/mevarx/Midas/internal/platform"
	"github.com/mevarx/Midas/internal/ui"
)

func TestCmdMoveRefusesHeldVaultLock(t *testing.T) {
	vault := t.TempDir()
	meta := filepath.Join(vault, ".midas")
	if err := os.MkdirAll(meta, 0o700); err != nil {
		t.Fatal(err)
	}
	handle, err := platform.Current().AcquireLock(filepath.Join(meta, "LOCK"))
	if err != nil {
		t.Fatalf("hold vault lock: %v", err)
	}
	t.Cleanup(func() { _ = handle.Release() })
	defs, err := apps.Builtins()
	if err != nil {
		t.Fatalf("builtin apps: %v", err)
	}
	var def *apps.Definition
	for _, d := range defs {
		if d.ID == "claude-code" {
			def = d
			break
		}
	}
	if def == nil {
		t.Fatal("builtin claude-code definition is missing")
	}
	// Sandbox the home so the expanded targets resolve into the test root
	// and the refusal check cannot observe (or depend on) the real profile.
	sandboxHomeEnv(t, vault)
	var sources []string
	for _, target := range def.Targets {
		if target.Path() == "" {
			continue
		}
		src, err := apps.ExpandTarget(target)
		if err != nil {
			t.Fatalf("expand target %s: %v", target.Name, err)
		}
		sources = append(sources, src)
	}
	existed := make(map[string]bool, len(sources))
	for _, src := range sources {
		_, statErr := os.Lstat(src)
		existed[src] = statErr == nil
	}

	var out, stderr bytes.Buffer
	ctx := &Ctx{
		G:   Global{Vault: vault},
		Cfg: &config.Config{Vault: vault, Backup: "none", Verify: "size"},
		UI:  &ui.UI{Out: &out, Err: &stderr},
	}
	moveErr := ctx.cmdMove([]string{"claude-code"})
	if moveErr == nil {
		t.Fatal("move succeeded while the vault lock was held")
	}
	if got := exitCode(moveErr); got != ExitGeneral {
		t.Fatalf("exit code = %d, want %d (%v)", got, ExitGeneral, moveErr)
	}
	msg := strings.ToLower(moveErr.Error())
	if !strings.Contains(msg, "another midas operation") || !strings.Contains(msg, "using vault") {
		t.Fatalf("lock contention message is unclear: %v", moveErr)
	}
	if mover.JournalExists(vault, "claude-code", "data") {
		t.Fatal("a journal was created despite lock contention")
	}
	for _, src := range sources {
		if _, statErr := os.Lstat(src); (statErr == nil) != existed[src] {
			t.Fatalf("source %s changed during a refused move", src)
		}
	}
}

// TestVaultLockHelperProcess is not a real test: it is re-executed as a child
// process by TestVaultLockIsExclusiveAcrossProcesses to hold the vault lock
// from a second process until stdin is closed.
func TestVaultLockHelperProcess(t *testing.T) {
	if os.Getenv("MIDAS_TEST_LOCK_HELPER") != "1" {
		return
	}
	handle, err := platform.Current().AcquireLock(os.Getenv("MIDAS_TEST_LOCK_PATH"))
	if err != nil {
		fmt.Println("busy")
		os.Exit(2)
	}
	fmt.Println("held")
	os.Stdout.Sync()
	_, _ = io.ReadAll(os.Stdin) // hold the lock until the parent closes stdin
	_ = handle.Release()
	os.Exit(0)
}

// TestVaultLockIsExclusiveAcrossProcesses verifies the vault lock from both
// directions across a real process boundary, which in-process lock tests
// cannot cover: a lock held by another process must refuse acquisition, and a
// released lock must become available again.
func TestVaultLockIsExclusiveAcrossProcesses(t *testing.T) {
	vault := t.TempDir()
	meta := filepath.Join(vault, ".midas")
	if err := os.MkdirAll(meta, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(meta, "LOCK")

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestVaultLockHelperProcess$", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), "MIDAS_TEST_LOCK_HELPER=1", "MIDAS_TEST_LOCK_PATH="+lockPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})

	// Wait until the child reports the lock held.
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("helper did not report the lock state: %v", err)
	}
	if strings.TrimSpace(line) != "held" {
		t.Fatalf("helper could not take the lock: %s", line)
	}

	// A second process must be refused while the child holds the lock.
	handle, err := platform.Current().AcquireLock(lockPath)
	if err == nil {
		_ = handle.Release()
		t.Fatal("acquired the vault lock while another process held it")
	}
	var locked *platform.LockedError
	if !errors.As(err, &locked) {
		t.Fatalf("expected a lock-contention error, got %v", err)
	}

	// After the holder exits, the lock must be available again.
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper process failed to release and exit cleanly: %v", err)
	}
	reacquired, err := platform.Current().AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("lock was not released after the holder exited: %v", err)
	}
	_ = reacquired.Release()
}
