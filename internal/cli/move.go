package cli

import (
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mevarx/Midas/internal/apps"
	"github.com/mevarx/Midas/internal/backup"
	"github.com/mevarx/Midas/internal/manifest"
	"github.com/mevarx/Midas/internal/mover"
	"github.com/mevarx/Midas/internal/platform"
	"github.com/mevarx/Midas/internal/snapshot"
	"github.com/mevarx/Midas/internal/ui"
)

// stringList collects a repeatable flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// moveParams carries the per-invocation move flags shared by every app in
// the run.
type moveParams struct {
	targets      []string
	mode         string
	backupRoot   string
	restorePoint string
	force        bool
	workers      int
	understood   bool
}

// moveSummary is the per-app result used by `move --all` reporting.
type moveSummary struct {
	App        string   `json:"app"`
	Mode       string   `json:"mode,omitempty"`
	Targets    int      `json:"targets"`
	BackupSets []string `json:"backup_sets,omitempty"`
	Error      string   `json:"error,omitempty"`
}

func (c *Ctx) cmdMove(args []string) error {
	fs := c.newFlagSet("move", "move <app> [--target <name>] [--backup full|essential|none] | move --all")
	vaultF, cfgF, dry, yes, jsonF, verbose := c.addGlobal(fs)
	var targetFlags stringList
	fs.Var(&targetFlags, "target", "move only this target (repeatable)")
	backupMode := fs.String("backup", "", "backup mode: full|essential|none (default from config)")
	backupDirF := fs.String("backup-dir", "", "backup root for this move")
	restorePointF := fs.String("restore-point", "", "auto|require|skip")
	force := fs.Bool("force", false, "move even if the app appears to be running")
	workers := fs.Int("copy-workers", 1, "bounded copy workers (1-16; default 1)")
	understood := fs.Bool("i-understand-no-backup", false, "required with --backup=none")
	all := fs.Bool("all", false, "move every app that has targets to move")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil // usage was printed by fs.Usage
		}
		return failf(ExitUsage, "%v", err)
	}
	if err := c.syncGlobal(vaultF, cfgF, dry, yes, jsonF, verbose); err != nil {
		return err
	}
	if *workers < 1 || *workers > 16 {
		return failf(ExitUsage, "--copy-workers must be between 1 and 16")
	}
	if *all && fs.NArg() > 0 {
		return failf(ExitUsage, "usage: midas move <app> [flags] or midas move --all [flags]")
	}
	if !*all && fs.NArg() != 1 {
		return failf(ExitUsage, "usage: midas move <app> [--target <name>]")
	}
	vault, err := c.requireVault()
	if err != nil {
		return err
	}
	if !c.G.DryRun {
		release, lerr := c.acquireVaultLock(vault)
		if lerr != nil {
			return lerr
		}
		defer release()
	}
	params := moveParams{
		targets:      targetFlags,
		mode:         *backupMode,
		backupRoot:   *backupDirF,
		restorePoint: *restorePointF,
		force:        *force,
		workers:      *workers,
		understood:   *understood,
	}

	var appIDs []string
	if *all {
		defs, err := apps.All()
		if err != nil {
			return err
		}
		if len(defs) == 0 {
			return failf(ExitUsage, "no app definitions found")
		}
		for _, d := range defs {
			appIDs = append(appIDs, d.ID)
		}
	} else {
		appIDs = []string{fs.Arg(0)}
	}

	var summaries []moveSummary
	var firstErr error
	for i, appID := range appIDs {
		if *all {
			def, err := apps.Get(appID)
			if err != nil {
				return err
			}
			// One inapplicable or invalid definition must not abort the
			// whole batch; it is reported and skipped.
			if errs := apps.ValidateForHost(def, vault); len(errs) > 0 {
				c.UI.Warnf("skipping %s: app definition is invalid on this host:\n  %v", appID, errs)
				summaries = append(summaries, moveSummary{App: appID, Error: "invalid app definition for this host"})
				continue
			}
		}
		s, err := c.moveOneApp(appID, vault, params)
		if s != nil {
			summaries = append(summaries, *s)
		}
		if err != nil {
			c.Logf("move failed app=%s: %v", appID, err)
			// A failed move leaves a recoverable state behind; proceeding
			// into the next app while the user has not seen this failure
			// would hide it. Stop the batch here.
			firstErr = err
			_ = i
			break
		}
	}
	if firstErr != nil && len(appIDs) == 1 {
		return firstErr
	}
	if c.G.JSON {
		if len(appIDs) == 1 {
			if firstErr != nil {
				return firstErr
			}
			return c.UI.PrintJSON(map[string]any{
				"app": summaries[0].App, "mode": summaries[0].Mode,
				"targets": summaries[0].Targets, "backup_sets": summaries[0].BackupSets,
			})
		}
		_ = c.UI.PrintJSON(map[string]any{"moves": summaries})
		if firstErr != nil {
			// The per-app error is already in the moves array; exit with the
			// failure code without printing a second JSON error document.
			return silent(firstErr)
		}
		return nil
	}
	if firstErr != nil {
		return firstErr
	}
	if *all {
		moved := 0
		for _, s := range summaries {
			moved += s.Targets
		}
		c.UI.Infof("move --all complete: %d target(s) moved across %d app(s)", moved, len(summaries))
	}
	return nil
}

func (c *Ctx) moveOneApp(appID, vault string, p moveParams) (*moveSummary, error) {
	def, err := c.app(appID)
	if err != nil {
		return nil, err
	}
	if errs := apps.ValidateForHost(def, vault); len(errs) > 0 {
		return nil, failf(ExitUsage, "app definition %s is invalid:\n  %v", def.ID, errs)
	}

	mode := p.mode
	if mode == "" {
		mode = c.Cfg.Backup
	}
	switch mode {
	case backup.ModeFull, backup.ModeEssential, backup.ModeNone:
	default:
		return nil, failf(ExitUsage, "--backup must be full, essential or none, got %q", mode)
	}
	rpPolicy := p.restorePoint
	if rpPolicy == "" {
		rpPolicy = c.Cfg.RestorePoint
	}
	backupRoot := p.backupRoot
	if backupRoot == "" {
		backupRoot = c.Cfg.EffectiveBackupDir(vault)
	}

	todo, err := c.selectMoveTargets(def, vault, p)
	if err != nil {
		return nil, err
	}
	if len(todo) == 0 {
		c.UI.Infof("nothing to move for %s", def.ID)
		return &moveSummary{App: def.ID, Mode: mode, Targets: 0}, nil
	}

	if err := c.refuserunning(def, p.force); err != nil {
		return nil, err
	}
	if mode != backup.ModeNone {
		if err := c.ensureBackupLocation(backupRoot); err != nil {
			return nil, failf(ExitBackupFailed, "%v", err)
		}
	}

	items, needVault, needBackup, sameVol, err := c.measureMoveSpace(def, vault, backupRoot, mode, todo)
	if err != nil {
		return nil, err
	}
	c.printMovePlan(def, vault, backupRoot, mode, rpPolicy, items, needVault, needBackup, sameVol)

	if c.G.DryRun {
		c.UI.Infof("dry run: nothing was changed")
		return &moveSummary{App: def.ID, Mode: mode, Targets: len(items)}, nil
	}

	if mode == backup.ModeNone {
		if !p.understood {
			return nil, failf(ExitUsage, "--backup=none also needs --i-understand-no-backup")
		}
		ok, err := c.UI.ConfirmTyped("No backup will be taken. This cannot be undone if something goes wrong.", "no backup")
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, failf(ExitUsage, "confirmation did not match; nothing was changed")
		}
	}

	ok, err := c.confirm(fmt.Sprintf("Move %d target(s) for %s?", len(items), def.ID), true)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, failf(ExitGeneral, "cancelled; nothing was changed")
	}

	createdSets, err := c.executeMove(def, vault, p, items, mode, rpPolicy)
	if err != nil {
		return nil, err
	}
	c.Logf("move complete app=%s mode=%s targets=%d", def.ID, mode, len(items))

	// Retention.
	if err := c.applyRetention(vault, createdSets); err != nil {
		c.UI.Warnf("%v", err)
	}
	// The "<N>d" policy sweeps expired sets here, on a mutating run that
	// already holds the vault lock — never from read-only commands.
	c.sweepRetention(vault)
	if len(createdSets) > 0 && !c.G.JSON {
		c.UI.Infof("backups are kept until you delete them: `midas backup delete <id>`")
	}
	return &moveSummary{
		App: def.ID, Mode: mode, Targets: len(items), BackupSets: setIDs(createdSets),
	}, nil
}

type movePlanItem struct {
	target    targetInfo
	bytes     uint64
	files     int
	copyBytes uint64
	backupEst backup.Estimate
}

// selectMoveTargets resolves and filters the app's targets, reporting
// (but not failing on) targets that are already moved, missing or broken.
func (c *Ctx) selectMoveTargets(def *apps.Definition, vault string, p moveParams) ([]targetInfo, error) {
	resolved, err := resolveTargets(def, vault)
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, n := range p.targets {
		if _, ok := def.TargetByName(n); !ok {
			return nil, failf(ExitUsage, "app %s has no target %q (targets: %s)", def.ID, n, strings.Join(def.TargetNames(), ", "))
		}
		wanted[n] = true
	}
	var todo []targetInfo
	for _, t := range resolved {
		if len(wanted) > 0 && !wanted[t.Name] {
			continue
		}
		switch {
		case t.Broken:
			c.UI.Warnf("%s/%s: link at %s is broken; run `midas doctor` instead of moving", def.ID, t.Name, t.Source)
		case t.IsLink:
			c.UI.Infof("%s/%s: already moved (link at %s)", def.ID, t.Name, t.Source)
		case !t.Exists:
			c.UI.Infof("%s/%s: %s does not exist; skipping", def.ID, t.Name, t.Source)
		case mover.PathExists(t.Dest):
			c.UI.Warnf("%s/%s: destination %s already exists; skipping", def.ID, t.Name, t.Dest)
		default:
			if mover.JournalExists(vault, def.ID, t.Name) {
				return nil, failf(ExitGeneral, "an incomplete move journal exists for %s/%s; run `midas resume %s` or `midas rollback %s`", def.ID, t.Name, def.ID, def.ID)
			}
			if pathOverlaps(t.Source, vault) {
				return nil, failf(ExitUsage, "refusing to move %q: the vault %q overlaps it (a vault inside a target would recurse)", t.Source, vault)
			}
			todo = append(todo, t)
		}
	}
	return todo, nil
}

// measureMoveSpace measures every pending target and verifies that the
// vault and backup locations have room for the copy and the backup
// (with a 10% margin). It returns the plan items and the aggregate needs.
func (c *Ctx) measureMoveSpace(def *apps.Definition, vault, backupRoot, mode string, todo []targetInfo) (items []movePlanItem, needVault, needBackup uint64, sameVol bool, err error) {
	// Pre-flight: sizes and space.

	items = make([]movePlanItem, 0, len(todo))
	var copyBytes, backupBytes uint64
	rule := def.EffectiveBackupRule()
	for _, t := range todo {
		b, f, err := mover.Measure(t.Source)
		if err != nil {
			return nil, 0, 0, false, err
		}
		it := movePlanItem{target: t, bytes: b, files: f}
		if mode == backup.ModeFull {
			it.backupEst = backup.Estimate{Bytes: int64(b), Files: f}
		} else if mode == backup.ModeEssential {
			est, err := backup.EstimateBackup(t.Source, mode, rule)
			if err != nil {
				return nil, 0, 0, false, err
			}
			it.backupEst = est
		}
		sameVolumeMove, volumeErr := mover.SameVolume(t.Source, vault)
		if volumeErr != nil {
			c.UI.Warnf("could not determine volume for %s; space estimate assumes a copy (%v)", t.Name, volumeErr)
		}
		if !sameVolumeMove {
			it.copyBytes = b
			copyBytes += b
		}
		items = append(items, it)
		if it.backupEst.Bytes > 0 {
			backupBytes += uint64(it.backupEst.Bytes)
		}
	}

	vaultFree, err := platform.Current().FreeSpace(vault)
	if err != nil {
		return nil, 0, 0, false, failf(ExitVaultUnreach, "cannot read free space on the vault: %v", err)
	}
	backupFree, err := platform.Current().FreeSpace(backupRoot)
	if err != nil {
		if mode != backup.ModeNone {
			return nil, 0, 0, false, failf(ExitBackupFailed, "cannot read free space on the backup location: %v", err)
		}
		backupFree = 0
	}
	var sameVolErr error
	sameVol, sameVolErr = mover.SameVolume(vault, backupRoot)
	_ = sameVolErr
	needVault = copyBytes + copyBytes/10
	needBackup = backupBytes + backupBytes/10
	if mode == backup.ModeNone {
		needBackup = 0
	}
	var missing []string
	if needBackup > 0 && sameVol {
		total := needVault + needBackup
		if total > vaultFree {
			missing = append(missing, fmt.Sprintf("vault and backup share a volume and together need %s, available %s",
				ui.FormatBytes(total), ui.FormatBytes(vaultFree)))
		}
	} else {
		if needVault > vaultFree {
			missing = append(missing, fmt.Sprintf("vault needs %s, has %s", ui.FormatBytes(needVault), ui.FormatBytes(vaultFree)))
		}
		if needBackup > backupFree {
			missing = append(missing, fmt.Sprintf("backup location needs %s, has %s", ui.FormatBytes(needBackup), ui.FormatBytes(backupFree)))
		}
	}
	if len(missing) > 0 {
		return nil, 0, 0, false, failf(ExitNoSpace, "not enough space: %s.\nUse --backup-dir on another drive, or deliberately choose --backup=essential (never silently downgraded).", strings.Join(missing, "; "))
	}
	return items, needVault, needBackup, sameVol, nil
}

// printMovePlan renders the human-readable move plan.
func (c *Ctx) printMovePlan(def *apps.Definition, vault, backupRoot, mode, rpPolicy string, items []movePlanItem, needVault, needBackup uint64, sameVol bool) {
	// Print the plan.
	c.UI.Infof("Move plan for %s (%s)", def.Name, def.ID)
	for _, it := range items {
		c.UI.Infof("  %s:", it.target.Name)
		c.UI.Infof("    from %s", it.target.Source)
		c.UI.Infof("    to   %s", it.target.Dest)
		c.UI.Infof("    %s in %d files", ui.FormatBytes(it.bytes), it.files)
		if it.copyBytes == 0 {
			c.UI.Infof("    destination: same-volume rename (no additional data space estimated)")
		} else {
			c.UI.Infof("    destination copy estimate: %s", ui.FormatBytes(it.copyBytes))
		}
		switch mode {
		case backup.ModeNone:
			c.UI.Infof("    backup: NONE (explicitly confirmed, not recommended)")
		default:
			c.UI.Infof("    backup: %s, about %s in %d files, under %s",
				mode, ui.FormatBytes(uint64(it.backupEst.Bytes)), it.backupEst.Files, filepath.Join(backupRoot, def.ID))
			if it.backupEst.SkippedFiles > 0 {
				c.UI.Infof("    not backed up: %d files, %s", it.backupEst.SkippedFiles, ui.FormatBytes(uint64(it.backupEst.SkippedBytes)))
			}
		}
	}
	if sameVol && mode != backup.ModeNone {
		c.UI.Warnf("the backup directory is on the same volume as the vault: one drive failure would destroy both. Use --backup-dir on a different drive.")
		if mode == backup.ModeFull {
			c.UI.Infof("  combined space needed on that volume: %s for cross-volume copies plus %s for the backup",
				ui.FormatBytes(needVault), ui.FormatBytes(needBackup))
		}
	}
	c.UI.Infof("  restore point: %s", rpPolicy)
	c.UI.Infof("  retention: %s", c.Cfg.BackupRetention)
}

// executeMove creates the backup set and runs the journaled move for every
// planned target, stopping at the first failure.
func (c *Ctx) executeMove(def *apps.Definition, vault string, p moveParams, items []movePlanItem, mode, rpPolicy string) ([]*backup.Set, error) {
	// The safety net: one restore-point attempt per move.
	rule := def.EffectiveBackupRule()
	rp, err := snapshot.Create(rpPolicy)
	if err != nil {
		return nil, failf(ExitBackupFailed, "%v", err)
	}
	if rp.Attempted && !rp.Created {
		c.UI.Warnf("restore point not created: %s", rp.Reason)
		c.UI.Warnf("restore points mainly protect system files, not your profile; the verified file backup is the real safety net")
	}

	m, err := manifest.Load(vault)
	if err != nil {
		return nil, err
	}
	mgr := c.backupManager(vault)
	var createdSets []*backup.Set

	for _, it := range items {
		appID := def.ID
		var set *backup.Set
		if mode != backup.ModeNone {
			estBytes := it.backupEst.Bytes
			progress := c.UI.NewProgress("backup "+it.target.Name, estBytes)
			set, err = mgr.Create(backup.CreateOptions{
				App:          appID,
				Target:       it.target.Name,
				OriginalPath: it.target.Source,
				Mode:         mode,
				Rule:         rule,
				HashVerify:   c.Cfg.Verify == "hash",
				Progress:     progress,
			}, rp)
			progress.Done()
			if err != nil {
				return nil, failf(ExitBackupFailed, "%v", err)
			}
			createdSets = append(createdSets, set)
			c.UI.Infof("backup set %s verified at %s", set.ID, set.Dir)
			if len(set.Skipped) > 0 {
				c.UI.Infof("  %d file(s) not covered by this backup (see `midas backup show %s`)", len(set.Skipped), set.ID)
			}
		}

		progress := c.UI.NewProgressWithCounts("move "+it.target.Name, int64(it.bytes), it.files)
		verifyProgress := c.UI.NewProgressWithCounts("verify "+it.target.Name, int64(it.bytes), it.files)
		if sameVolumeMove, verr := mover.SameVolume(it.target.Source, vault); verr == nil && sameVolumeMove {
			progress = nil
			verifyProgress = nil
		}
		var progReporter mover.Reporter
		if progress != nil {
			progReporter = progress
		}
		var verifyReporter mover.Reporter
		if verifyProgress != nil {
			verifyReporter = verifyProgress
		}
		entry, merr := mover.MoveTarget(mover.MoveOptions{
			App:               appID,
			Context:           c.Context,
			Workers:           p.workers,
			Target:            apps.Target{Name: it.target.Name},
			Source:            it.target.Source,
			Dest:              it.target.Dest,
			Vault:             vault,
			Verify:            c.Cfg.Verify,
			BackupSet:         set,
			NoBackupConfirmed: mode == backup.ModeNone,
			SourceBytes:       it.bytes,
			SourceFiles:       it.files,
			Manifest:          m,
			Progress:          progReporter,
			VerifyProgress:    verifyReporter,
			Stage:             func(stage, detail string) { c.UI.Verbosef("%s: %s", it.target.Name, detail) },
			Warn:              func(f string, a ...any) { c.UI.Warnf(f, a...) },
			Recheck:           func() error { return c.refuserunning(def, p.force) },
		})
		if merr != nil {
			if progress != nil {
				progress.Failed()
			}
			if verifyProgress != nil {
				verifyProgress.Failed()
			}
			c.Logf("move failed app=%s target=%s: %v", appID, it.target.Name, merr)
			if errorsIsVerify(merr) {
				return nil, failf(ExitVerifyFailed, "%v", merr)
			}
			// A mid-move re-check surfaces the wired c.refuserunning
			// codedError through MoveTarget's %w wrapping; keep its exit code.
			var coded *codedError
			if errors.As(merr, &coded) {
				return nil, failf(coded.code, "%v", merr)
			}
			return nil, failf(ExitGeneral, "%v", merr)
		}
		if progress != nil {
			progress.Done()
		}
		if verifyProgress != nil {
			verifyProgress.Done()
		}
		c.UI.Successf("%s/%s moved: %s -> %s", def.ID, it.target.Name, entry.OriginalPath, entry.VaultPath)
	}
	return createdSets, nil
}

func setIDs(sets []*backup.Set) []string {
	out := make([]string, 0, len(sets))
	for _, s := range sets {
		out = append(out, s.ID)
	}
	return out
}

func errorsIsVerify(err error) bool {
	return errors.Is(err, mover.ErrVerifyFailed)
}

// applyRetention implements keep / delete-on-success / <N>d with the
// protected Delete path. This run only creates sets, so <N>d does nothing
// here; the sweep runs from list/status.
func (c *Ctx) applyRetention(vault string, sets []*backup.Set) error {
	if len(sets) == 0 {
		return nil
	}
	switch c.Cfg.BackupRetention {
	case "delete-on-success":
		for _, s := range sets {
			if err := c.deleteBackupWithGuard(vault, s, true, nil); err != nil {
				return fmt.Errorf("retention: %v", err)
			}
		}
	case "keep":
		if c.G.Yes {
			return nil
		}
		for _, s := range sets {
			ok, err := c.UI.Confirm(fmt.Sprintf("Delete backup %s now?", s.ID), false)
			if err != nil {
				return err
			}
			if ok {
				if err := c.deleteBackupWithGuard(vault, s, true, nil); err != nil {
					return fmt.Errorf("backup %s: %v", s.ID, err)
				}
			}
		}
	}
	return nil
}
