package mover

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mevarx/Midas/internal/manifest"
	"github.com/mevarx/Midas/internal/platform"
)

// RestoreOptions reverses a completed move.
type RestoreOptions struct {
	App            string
	Target         string
	OperationID    string
	Context        context.Context
	Workers        int
	Source         string // original path
	Dest           string // vault path
	Vault          string
	KeepVaultCopy  bool
	Verify         string
	Manifest       *manifest.Manifest
	Progress       Reporter
	VerifyProgress Reporter
	Stage          func(stage, detail string)
	Warn           func(format string, a ...any)
	// Recheck is a point-in-time app-running check re-run immediately before
	// the destructive transition (removing the link and placing the original
	// data). A non-nil error aborts the restore; the vault copy is untouched.
	// A nil Recheck means no check is performed.
	Recheck func() error
}

// Restore copies an app's data back to its original location, verifies it,
// replaces the link, and only then touches the vault copy.
func Restore(o RestoreOptions) error {
	if o.Manifest == nil {
		return fmt.Errorf("restore requires a manifest")
	}
	if o.Stage == nil {
		o.Stage = func(string, string) {}
	}
	if o.Context == nil {
		o.Context = context.Background()
	}
	if o.Warn == nil {
		o.Warn = func(string, ...any) {}
	}
	if err := EnsureVaultAppDir(o.Vault, o.App); err != nil {
		return fmt.Errorf("validate vault app directory: %w", err)
	}
	if !PathExists(o.Dest) {
		return fmt.Errorf("vault copy %q is missing; cannot restore %s", o.Dest, o.Source)
	}
	partial := o.Source + ".midas-partial"
	if PathExists(partial) || PathExists(ownerPath(partial)) {
		return fmt.Errorf("partial path %q already exists; preserving it for recovery", partial)
	}
	if JournalExists(o.Vault, o.App, o.Target) {
		return fmt.Errorf("an operation journal already exists for %s/%s; inspect it with `midas doctor`", o.App, o.Target)
	}
	if o.OperationID == "" {
		id, err := NewOperationID()
		if err != nil {
			return err
		}
		o.OperationID = id
	}
	j := &Journal{OperationID: o.OperationID, Operation: "restore", App: o.App, Target: o.Target, State: StateRestoring, Source: o.Source, Dest: o.Dest, Partial: partial}
	if err := CreateJournal(o.Vault, j); err != nil {
		return fmt.Errorf("write restore journal: %w", err)
	}

	sameVolume, err := SameVolume(o.Dest, filepath.Dir(o.Source))
	if err != nil {
		o.Warn("could not determine volume relationship (%v); using the copy path", err)
		sameVolume = false
	}

	restored := false
	if sameVolume && !o.KeepVaultCopy {
		// Rename back is atomic on one volume.
		o.Stage("restoring", "renaming back (same volume)")
		if err := o.recheck(); err != nil {
			return err
		}
		if err := removeLinkIfAny(o.Source); err != nil {
			return err
		}
		if PathExists(o.Source) {
			return fmt.Errorf("original path %q already exists; refusing to overwrite", o.Source)
		}
		if err := os.Rename(o.Dest, o.Source); err != nil {
			return fmt.Errorf("rename vault copy back to %q: %w", o.Source, err)
		}
		restored = true
	} else {
		o.Stage("copying", "copying back from the vault")
		if err := MarkOwnedPath(filepath.Dir(partial), partial, o.OperationID, "restore-partial"); err != nil {
			return fmt.Errorf("claim restore partial path: %w", err)
		}
		if _, err := CopyTree(o.Dest, partial, CopyOptions{Progress: o.Progress, Context: o.Context, Workers: o.Workers, StageWritable: true}); err != nil {
			return fmt.Errorf("copy back failed, link and vault copy untouched; partial data preserved at %s: %w", partial, err)
		}
		j.State = StateVerifying
		if err := SaveJournal(o.Vault, j); err != nil {
			return fmt.Errorf("write restore verification state: %w", err)
		}
		o.Stage("verifying", "verifying copied data")
		if _, err := VerifyTreeContext(o.Context, o.Dest, partial, o.Verify == "hash", o.Workers, o.VerifyProgress); err != nil {
			return fmt.Errorf("%w: %v; link and vault copy untouched", ErrVerifyFailed, err)
		}
		// The staged copy was created writable; restore the vault tree's
		// modes before the commit state and rename.
		if err := applyTreeModes(o.Dest, partial); err != nil {
			return fmt.Errorf("apply original modes to staged restore copy: %w; link and vault copy untouched", err)
		}
		j.State = StateRenaming
		if err := SaveJournal(o.Vault, j); err != nil {
			return fmt.Errorf("write restore commit state: %w", err)
		}
		if err := o.recheck(); err != nil {
			return err
		}
		if err := removeLinkIfAny(o.Source); err != nil {
			return err
		}
		if PathExists(o.Source) {
			return fmt.Errorf("original path %q already exists; refusing to overwrite", o.Source)
		}
		if err := os.Rename(partial, o.Source); err != nil {
			return fmt.Errorf("move verified copy into place: %w", err)
		}
		// The verified data is already committed at o.Source; a metadata
		// cleanup failure must never fail the restore. The marker is stale
		// and doctor can reconcile it.
		if err := ForgetOwnership(filepath.Dir(partial), partial, o.OperationID, "restore-partial"); err != nil {
			o.Warn("the restored data is in place, but ownership metadata at %s could not be cleared (%v); the data is safe and `midas doctor` can reconcile the stale marker", ownerPath(partial), err)
		}
		restored = true
	}

	if !restored {
		return fmt.Errorf("restore did not complete")
	}

	o.Manifest.Remove(o.App, o.Target)
	if err := o.Manifest.Save(o.Vault); err != nil {
		return fmt.Errorf("data is restored, but the manifest could not be updated: %w", err)
	}
	if !o.KeepVaultCopy {
		if err := MarkExistingOwnedPath(filepath.Dir(o.Dest), o.Dest, o.OperationID, "restore-vault-copy"); err != nil {
			o.Warn("data is restored, but the vault copy at %s could not be claimed for cleanup: %v", o.Dest, err)
		} else if err := RemoveOwnedPath(filepath.Dir(o.Dest), o.Dest, o.OperationID, "restore-vault-copy"); err != nil {
			o.Warn("data is restored, but the vault copy at %s could not be removed: %v", o.Dest, err)
		}
	} else {
		o.Stage("done", "vault copy kept at "+o.Dest)
	}
	j.State = StateDone
	if err := SaveJournal(o.Vault, j); err != nil {
		return fmt.Errorf("restore completed but final journal state could not be saved: %w", err)
	}
	if err := RemoveJournal(o.Vault, o.App, o.Target); err != nil {
		return fmt.Errorf("restore completed but journal could not be removed: %w", err)
	}
	return nil
}

func (o RestoreOptions) recheck() error {
	if o.Recheck == nil {
		return nil
	}
	if err := o.Recheck(); err != nil {
		return fmt.Errorf("app started running during the restore: %w", err)
	}
	return nil
}

func removeLinkIfAny(p string) error {
	_, isLink, err := platform.Current().ReadLink(p)
	if err != nil {
		return err
	}
	if !isLink {
		return nil
	}
	return platform.Current().RemoveLink(p)
}
