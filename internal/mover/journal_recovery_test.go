package mover

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mevarx/Midas/internal/apps"
	"github.com/mevarx/Midas/internal/manifest"
	"github.com/mevarx/Midas/internal/platform"
)

// TestRollbackRecoversEveryMoveJournalState drives Rollback against a real
// filesystem seeded for every move journal state, so the crash windows the
// state machine passes through are each covered by an actual recovery:
//
//	copying/verifying       crash mid-copy: original untouched at source
//	renaming (uncommitted)  crash before the partial was renamed: original untouched
//	renaming (committed)    crash after the rename into the vault: restore the vault copy
//	swapping                crash after source -> .midas-bak: restore from .midas-bak
//	linking/cleanup/done    crash with the link in place: restore the vault copy
//
// Every row must end with the original data back at the source path as a real
// directory and no journal left behind.
func TestRollbackRecoversEveryMoveJournalState(t *testing.T) {
	type row struct {
		name       string
		state      string
		seed       func(t *testing.T, source, dest, bak, partial string)
		wantSource string // expected rep.SourceUsed
		wantDest   string // "gone" or "kept"
	}
	rows := []row{
		{
			name: "copying", state: StateCopying,
			seed: func(t *testing.T, source, dest, bak, partial string) {
				writeSourceFixture(t, source)
				seedOwnedPartial(t, partial)
			},
			wantSource: "the original (still in place; nothing to restore)",
			wantDest:   "gone",
		},
		{
			name: "verifying", state: StateVerifying,
			seed: func(t *testing.T, source, dest, bak, partial string) {
				writeSourceFixture(t, source)
				seedOwnedPartial(t, partial)
			},
			wantSource: "the original (still in place; nothing to restore)",
			wantDest:   "gone",
		},
		{
			name: "renaming before the partial was renamed", state: StateRenaming,
			seed: func(t *testing.T, source, dest, bak, partial string) {
				writeSourceFixture(t, source)
				seedOwnedPartial(t, partial)
			},
			wantSource: "the original (still in place; nothing to restore)",
			wantDest:   "gone",
		},
		{
			name: "renaming after the vault commit", state: StateRenaming,
			seed: func(t *testing.T, source, dest, bak, partial string) {
				if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
					t.Fatal(err)
				}
				seedCommittedDest(t, dest)
			},
			wantSource: "the verified vault copy",
			wantDest:   "gone",
		},
		{
			name: "swapping with the original aside", state: StateSwapping,
			seed: func(t *testing.T, source, dest, bak, partial string) {
				seedCommittedDest(t, dest)
				seedBak(t, bak)
			},
			wantSource: "the untouched original (.midas-bak)",
			wantDest:   "kept",
		},
		{
			name: "linking", state: StateLinking,
			seed: func(t *testing.T, source, dest, bak, partial string) {
				seedCommittedDest(t, dest)
				seedLink(t, source, dest)
			},
			wantSource: "the verified vault copy",
			wantDest:   "gone",
		},
		{
			name: "cleanup", state: StateCleanup,
			seed: func(t *testing.T, source, dest, bak, partial string) {
				seedCommittedDest(t, dest)
				seedLink(t, source, dest)
			},
			wantSource: "the verified vault copy",
			wantDest:   "gone",
		},
		{
			name: "done", state: StateDone,
			seed: func(t *testing.T, source, dest, bak, partial string) {
				seedCommittedDest(t, dest)
				seedLink(t, source, dest)
			},
			wantSource: "the verified vault copy",
			wantDest:   "gone",
		},
	}

	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, "home", "data")
			vault := filepath.Join(root, "vault")
			dest := filepath.Join(vault, "apps", "example", "data")
			bak := source + ".midas-bak"
			partial := dest + ".midas-partial"
			if err := os.MkdirAll(vault, 0o700); err != nil {
				t.Fatal(err)
			}
			r.seed(t, source, dest, bak, partial)
			id, err := NewOperationID()
			if err != nil {
				t.Fatal(err)
			}
			if err := SaveJournal(vault, &Journal{
				OperationID: id, Operation: "move", App: "example", Target: "data", State: r.state,
				Source: source, Dest: dest, Partial: partial, Bak: bak,
			}); err != nil {
				t.Fatal(err)
			}

			rep, err := Rollback(RollbackOptions{
				App: "example", Target: "data", Source: source, Dest: dest, Vault: vault,
				Manifest: manifest.Empty(),
			})
			if err != nil {
				t.Fatalf("rollback from state %s: %v", r.state, err)
			}
			if rep.SourceUsed != r.wantSource {
				t.Fatalf("rep.SourceUsed = %q, want %q", rep.SourceUsed, r.wantSource)
			}
			assertRealDirectory(t, source, fmt.Sprintf("source after rollback from %s", r.state))
			if got, rerr := os.ReadFile(filepath.Join(source, "state")); rerr != nil || string(got) != "value" {
				t.Fatalf("rollback from %s did not restore the original data: %q, %v", r.state, got, rerr)
			}
			switch r.wantDest {
			case "gone":
				if PathExists(dest) {
					t.Fatalf("rollback from %s left the vault copy at %s", r.state, dest)
				}
			case "kept":
				if !PathExists(dest) {
					t.Fatalf("rollback from %s removed the vault copy Midas keeps", r.state)
				}
			}
			assertNoJournal(t, vault, "example", "data")
		})
	}
}

// TestMoveResumeRefusesNonResumableJournalStates pins that only the copy and
// verify states may resume, and that a refusal changes nothing on disk.
func TestMoveResumeRefusesNonResumableJournalStates(t *testing.T) {
	for _, state := range []string{StateRenaming, StateSwapping, StateLinking, StateCleanup, StateDone, StateRestoring, StateRollingBack, StateRolledBack, StateNeedsRecovery} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, "home", "data")
			vault := filepath.Join(root, "vault")
			dest := filepath.Join(vault, "apps", "example", "data")
			writeSourceFixture(t, source)
			if err := os.MkdirAll(vault, 0o700); err != nil {
				t.Fatal(err)
			}
			id, err := NewOperationID()
			if err != nil {
				t.Fatal(err)
			}
			if err := SaveJournal(vault, &Journal{
				OperationID: id, Operation: "move", App: "example", Target: "data", State: state,
				Source: source, Dest: dest, Partial: dest + ".midas-partial", Bak: source + ".midas-bak",
			}); err != nil {
				t.Fatal(err)
			}
			_, err = MoveTarget(MoveOptions{
				App: "example", Target: apps.Target{Name: "data"}, Resume: true, OperationID: id,
				Source: source, Dest: dest, Vault: vault, Verify: "size",
				NoBackupConfirmed: true, Manifest: manifest.Empty(),
			})
			if err == nil {
				t.Fatalf("resume from state %s unexpectedly succeeded", state)
			}
			if !strings.Contains(err.Error(), "not eligible for safe resume") {
				t.Fatalf("resume from state %s failed with an unclear error: %v", state, err)
			}
			assertRealDirectory(t, source, "source after refused resume")
			if PathExists(dest) {
				t.Fatalf("refused resume from %s created the destination", state)
			}
		})
	}
}

// seedCommittedDest seeds the vault destination with the verified data, as it
// exists after the partial was renamed into place. The original path's parent
// is created too: a real user home always exists.
func seedCommittedDest(t *testing.T, dest string) {
	t.Helper()
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "state"), []byte("value"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// seedOwnedPartial seeds a stale owned move partial.
func seedOwnedPartial(t *testing.T, partial string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(partial), 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	if err := MarkOwnedPath(filepath.Dir(partial), partial, id, "move-partial"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = RemoveOwnedPath(filepath.Dir(partial), partial, id, "move-partial") })
	if err := os.Mkdir(partial, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial, "incomplete"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// seedBak seeds the untouched-original folder.
func seedBak(t *testing.T, bak string) {
	t.Helper()
	if err := os.MkdirAll(bak, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bak, "state"), []byte("value"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// seedLink places the link at the original path, as the state machine does
// right after the swap. The original path's parent is created too: a real
// user home always exists.
func seedLink(t *testing.T, source, dest string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := platform.Current().CreateLink(source, dest); err != nil {
		t.Fatal(err)
	}
}

// validateJournal must accept a source on a different drive from the vault:
// filepath.Rel errors across drive letters and the old inline check treated
// that error as "source path overlaps the vault".
func TestValidateJournalAcceptsCrossVolumeSource(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drive-letter volumes exist only on Windows")
	}
	j := &Journal{
		Schema:    1,
		Operation: "move", App: "app", Target: "t", State: StateCopying,
		OperationID: validTestOperationID(),
		Source:      `C:\Users\tester\.claude`,
		Dest:        `D:\vault\apps\app\t`,
		Partial:     `D:\vault\apps\app\t.midas-partial`,
		Bak:         `C:\Users\tester\.claude.midas-bak`,
	}
	if err := validateJournal(`D:\vault`, j, "app", "t"); err != nil {
		t.Fatalf("cross-volume journal rejected: %v", err)
	}
	j.Source = `D:\vault\apps\app\t\inside`
	if err := validateJournal(`D:\vault`, j, "app", "t"); err == nil {
		t.Fatal("source path inside the vault was accepted")
	}
}

func validTestOperationID() string {
	id, err := NewOperationID()
	if err != nil {
		panic(err)
	}
	return id
}
