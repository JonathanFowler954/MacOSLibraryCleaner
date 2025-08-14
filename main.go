package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

// App holds the application's dependencies and state.
type App struct {
	logger    *slog.Logger
	stdin     io.Reader
	stdout    io.Writer
	apply     bool
	noBackup  bool
	targetDir string
	topN      int
}

// cleanupTarget defines a location to be considered for cleanup.
type cleanupTarget struct {
	Path         string
	Description  string
	ContentsOnly bool  // if true, delete only contents (keep dir)
	DefaultClean bool  // default action for the prompt
	Size         int64 // populated concurrently
	mu           sync.Mutex
}

func main() {
	// Use the new structured logger (slog)
	logFile, stamp, err := setupLogging()
	if err != nil {
		slog.Error("Failed to set up logging", "error", err)
		os.Exit(1)
	}
	defer logFile.Close()

	// Setup and parse flags
	apply := flag.Bool("apply", false, "Perform deletions (default: dry-run)")
	noBackup := flag.Bool("no-backup", false, "Skip creating a .tgz backup before deletion")
	targetDir := flag.String("target", defaultLibrary(), "Target Library directory")
	topN := flag.Int("top", 20, "Show top N items in Caches/Logs")
	flag.Parse()

	app := &App{
		logger:    slog.Default(),
		stdin:     os.Stdin,
		stdout:    os.Stdout,
		apply:     *apply,
		noBackup:  *noBackup,
		targetDir: *targetDir,
		topN:      *topN,
	}

	// Create a main context for the application
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slog.Info("macOS Library Cleanup (Go)", "time", time.Now().Format(time.RFC1123))
	slog.Info("Starting run", "target", app.targetDir, "mode", Ternary(app.apply, "APPLY", "DRY-RUN"), "log", logFile.Name())

	if err := app.Run(ctx, stamp); err != nil {
		slog.Error("Application failed", "error", err)
		os.Exit(1)
	}

	slog.Info("Cleanup finished.", "report", logFile.Name())
}

// Run executes the main logic of the cleanup tool.
func (a *App) Run(ctx context.Context, stamp string) error {
	if runtime.GOOS != "darwin" {
		return errors.New("this tool is intended for macOS (Darwin)")
	}
	if fi, err := os.Stat(a.targetDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("target not found or not a directory: %s", a.targetDir)
	}

	targets := a.getCleanupTargets()

	a.logger.Info("Performing initial size scan (concurrent)...")
	a.calculateAllSizes(ctx, targets)
	for _, t := range targets {
		if t.Size > 0 {
			a.logger.Info("Initial size", "path", t.Description, "size", formatBytes(t.Size))
		}
	}
	printSeparator(a.stdout)

	a.listTopChildren(ctx, filepath.Join(a.targetDir, "Caches"))
	a.listTopChildren(ctx, filepath.Join(a.targetDir, "Logs"))

	// Build the deletion plan interactively
	plan := a.buildPlan(targets)

	// Offer to empty the Trash
	a.emptyTrash(ctx)

	if len(plan) == 0 {
		a.logger.Info("Nothing selected for Library cleanup. Exiting.")
		return nil
	}

	a.logPlan(plan)

	// Handle backup
	var backupPath string
	if !a.noBackup {
		backupPath = filepath.Join(homeDir(), fmt.Sprintf("Library-Cleanup-Backup-%s.tgz", stamp))
		if a.confirm(fmt.Sprintf("Create a compressed backup at: %s?", backupPath), true) {
			if err := createTarBackup(ctx, backupPath, plan); err != nil {
				a.logger.Warn("Backup failed, skipping.", "error", err)
			} else {
				size, _ := dirSize(ctx, backupPath)
				a.logger.Info("Backup created", "path", backupPath, "size", formatBytes(size))
			}
		} else {
			a.logger.Info("Skipping backup at user request.")
		}
	} else {
		a.logger.Info("Backup disabled via --no-backup.")
	}
	printSeparator(a.stdout)

	// Execute deletion
	if a.apply {
		if a.confirm("Proceed with deletion of Library items?", true) {
			a.executePlan(ctx, plan)
			a.logger.Info("Cleanup of Library items complete.")
		} else {
			a.logger.Info("Deletion of Library items canceled.")
		}
	} else {
		a.logger.Info("Dry-run complete. Re-run with --apply when ready.")
	}
	printSeparator(a.stdout)

	// Post-cleanup size check
	a.logger.Info("Post-cleanup size check (may match pre-clean in dry-run):")
	a.calculateAllSizes(ctx, targets) // Recalculate sizes
	for _, t := range targets {
		if exists(t.Path) {
			a.logger.Info("Final size", "path", t.Description, "size", formatBytes(t.Size))
		}
	}

	return nil
}

// emptyTrash checks the user's Trash directory and offers to empty it.
func (a *App) emptyTrash(ctx context.Context) {
	trashPath := filepath.Join(homeDir(), ".Trash")
	if !exists(trashPath) {
		return // No trash directory found
	}

	size, err := dirSize(ctx, trashPath)
	if err != nil || size == 0 {
		return // Nothing in trash or error calculating size
	}

	printSeparator(a.stdout)
	prompt := fmt.Sprintf("Empty the Trash? (%s)", formatBytes(size))
	if a.confirm(prompt, true) {
		if a.apply {
			a.logger.Info("Emptying Trash...", "path", trashPath)
			if err := deleteDirContents(trashPath); err != nil {
				a.logger.Error("Failed to empty Trash", "error", err)
			} else {
				a.logger.Info("Trash has been emptied.")
			}
		} else {
			a.logger.Info("Dry-run: Would have emptied the Trash.", "path", trashPath)
		}
	}
}

// getCleanupTargets defines all potential items for cleanup.
func (a *App) getCleanupTargets() []*cleanupTarget {
	lib := a.targetDir
	targets := []*cleanupTarget{
		{Path: filepath.Join(lib, "Caches"), Description: "System Caches", ContentsOnly: true, DefaultClean: true},
		{Path: filepath.Join(lib, "Logs"), Description: "System Logs", ContentsOnly: true, DefaultClean: true},
		{Path: filepath.Join(lib, "Developer", "Xcode", "DerivedData"), Description: "Xcode DerivedData", DefaultClean: false},
		{Path: filepath.Join(lib, "Developer", "Xcode", "Archives"), Description: "Xcode Archives", DefaultClean: false},
		{Path: filepath.Join(lib, "Developer", "CoreSimulator", "Caches"), Description: "Simulator Caches", DefaultClean: false},
		{Path: filepath.Join(lib, "Application Support", "MobileSync", "Backup"), Description: "iOS Backups", DefaultClean: false},
		{Path: filepath.Join(lib, "Application Support", "Spotify", "PersistentCache"), Description: "Spotify Cache", DefaultClean: true},
		{Path: filepath.Join(lib, "Application Support", "Code", "Cache"), Description: "VSCode Cache", DefaultClean: true},
		{Path: filepath.Join(lib, "Application Support", "Code", "CachedData"), Description: "VSCode User Data Cache", DefaultClean: true},
		{Path: filepath.Join(lib, "Application Support", "Google", "Chrome", "Default", "Code Cache"), Description: "Chrome Code Cache", DefaultClean: true},
	}

	// Dynamically find Firefox caches
	firefoxProfiles := filepath.Join(lib, "Application Support", "Firefox", "Profiles")
	if exists(firefoxProfiles) {
		_ = filepath.WalkDir(firefoxProfiles, func(p string, d os.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			if strings.EqualFold(d.Name(), "cache2") {
				targets = append(targets, &cleanupTarget{Path: p, Description: fmt.Sprintf("Firefox Cache (%s)", filepath.Base(filepath.Dir(p))), DefaultClean: true})
			}
			return nil
		})
	}
	return targets
}

// calculateAllSizes calculates the size of all targets concurrently.
func (a *App) calculateAllSizes(ctx context.Context, targets []*cleanupTarget) {
	g, gCtx := errgroup.WithContext(ctx)
	for _, t := range targets {
		target := t // https://golang.org/doc/faq#closures_and_goroutines
		if !exists(target.Path) {
			continue
		}
		g.Go(func() error {
			size, err := dirSize(gCtx, target.Path)
			if err != nil {
				// Log non-critical error but don't stop other calculations
				a.logger.Warn("Could not calculate size", "path", target.Path, "error", err)
				return nil
			}
			target.mu.Lock()
			target.Size = size
			target.mu.Unlock()
			return nil
		})
	}
	_ = g.Wait() // Wait for all size calculations to finish
}

// buildPlan interactively asks the user which targets to include.
func (a *App) buildPlan(targets []*cleanupTarget) []*cleanupTarget {
	var plan []*cleanupTarget
	for _, t := range targets {
		if t.Size == 0 && !exists(t.Path) {
			continue
		}
		prompt := fmt.Sprintf("Clear %s? (%s)", t.Description, formatBytes(t.Size))
		if a.confirm(prompt, t.DefaultClean) {
			plan = append(plan, t)
		}
	}
	return plan
}

// logPlan prints the items queued for deletion.
func (a *App) logPlan(plan []*cleanupTarget) {
	printSeparator(a.stdout)
	a.logger.Info("Items queued for deletion:")
	for _, t := range plan {
		attrs := []any{slog.String("path", t.Path)}
		if t.ContentsOnly {
			attrs = append(attrs, slog.Bool("contentsOnly", true))
		}
		a.logger.Log(context.Background(), slog.LevelInfo, "  - Queued", attrs...)
	}
	printSeparator(a.stdout)
}

// executePlan performs the file deletions concurrently.
func (a *App) executePlan(ctx context.Context, plan []*cleanupTarget) {
	g, _ := errgroup.WithContext(ctx)
	for _, t := range plan {
		target := t
		g.Go(func() error {
			var err error
			if target.ContentsOnly {
				err = deleteDirContents(target.Path)
			} else {
				err = os.RemoveAll(target.Path)
			}
			if err != nil {
				a.logger.Error("Deletion failed", "path", target.Path, "error", err)
			} else {
				a.logger.Info("Deleted", "path", target.Path)
			}
			return nil // Don't let one failure stop others
		})
	}
	_ = g.Wait()
}

// --- Helper Functions ---

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}

func defaultLibrary() string {
	if h := homeDir(); h != "" {
		return filepath.Join(h, "Library")
	}
	return ""
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// dirSize calculates directory size concurrently.
func dirSize(ctx context.Context, path string) (int64, error) {
	var total int64
	sem := semaphore.NewWeighted(int64(runtime.NumCPU() * 4)) // Limit concurrency
	g, gCtx := errgroup.WithContext(ctx)

	err := filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}

		if err := sem.Acquire(gCtx, 1); err != nil {
			return err // Context was canceled
		}

		g.Go(func() error {
			defer sem.Release(1)
			info, err := d.Info()
			if err != nil {
				// File might have been deleted between WalkDir and Info call
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			// Use atomic operation for thread-safe addition
			atomic.AddInt64(&total, info.Size())
			return nil
		})
		return nil
	})

	if err != nil {
		return 0, err
	}

	if err := g.Wait(); err != nil {
		return 0, err
	}

	return total, nil
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}

	// Use 'G' for GiB, 'M' for MiB, etc. to be precise
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// listTopChildren concurrently finds the largest subdirectories.
func (a *App) listTopChildren(ctx context.Context, dir string) {
	if !exists(dir) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		a.logger.Warn("Could not read directory for top items", "dir", dir, "error", err)
		return
	}

	type item struct {
		name string
		size int64
	}
	items := make(chan item, len(entries))
	g, gCtx := errgroup.WithContext(ctx)

	for _, e := range entries {
		entry := e
		g.Go(func() error {
			p := filepath.Join(dir, entry.Name())
			size, err := dirSize(gCtx, p)
			if err != nil {
				// Log and continue, don't fail the whole group
				a.logger.Debug("Skipping item in top list", "path", p, "error", err)
				return nil
			}
			items <- item{name: p, size: size}
			return nil
		})
	}

	err = g.Wait()
	if err != nil {
		a.logger.Warn("Error occurred while listing top children", "dir", dir, "error", err)
	}
	close(items)

	var sortedItems []item
	for it := range items {
		sortedItems = append(sortedItems, it)
	}

	// Sort items by size in descending order
	slices.SortFunc(sortedItems, func(a, b item) int {
		if a.size == b.size {
			return 0
		}
		if a.size > b.size {
			return -1 // a comes first
		}
		return 1 // b comes first
	})

	if len(sortedItems) > a.topN {
		sortedItems = sortedItems[:a.topN]
	}

	a.logger.Info(fmt.Sprintf("Top %d items in: %s", a.topN, dir))
	for _, it := range sortedItems {
		if it.size > 0 {
			fmt.Fprintf(a.stdout, "%10s  %s\n", formatBytes(it.size), it.name)
		}
	}
	printSeparator(a.stdout)
}

func (a *App) confirm(prompt string, defYes bool) bool {
	br := bufio.NewReader(a.stdin)
	var choice string
	if defYes {
		choice = "[Y/n]"
	} else {
		choice = "[y/N]"
	}

	for {
		fmt.Fprintf(a.stdout, "%s %s ", prompt, choice)
		line, err := br.ReadString('\n')
		if err != nil {
			return false
		}
		line = strings.TrimSpace(strings.ToLower(line))
		if line == "" {
			return defYes
		}
		if strings.HasPrefix(line, "y") {
			return true
		}
		if strings.HasPrefix(line, "n") {
			return false
		}
	}
}

func deleteDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	g, _ := errgroup.WithContext(context.Background())
	for _, entry := range entries {
		e := entry
		g.Go(func() error {
			path := filepath.Join(dir, e.Name())
			if err := os.RemoveAll(path); err != nil {
				// Log error but attempt to continue
				slog.Warn("Failed to delete item, continuing...", "path", path, "error", err)
				return err // Return error to be collected by errgroup
			}
			return nil
		})
	}
	return g.Wait()
}

func createTarBackup(ctx context.Context, dst string, plan []*cleanupTarget) error {
	tarPath, err := exec.LookPath("tar")
	if err != nil {
		return errors.New("'tar' command not found in PATH")
	}

	var pathsToBackup []string
	for _, t := range plan {
		if t.ContentsOnly {
			entries, err := os.ReadDir(t.Path)
			if err != nil {
				continue // Skip if unreadable
			}
			for _, e := range entries {
				pathsToBackup = append(pathsToBackup, filepath.Join(t.Path, e.Name()))
			}
		} else {
			pathsToBackup = append(pathsToBackup, t.Path)
		}
	}

	if len(pathsToBackup) == 0 {
		return errors.New("nothing to back up")
	}

	// Use exec.CommandContext to allow cancellation
	args := append([]string{"-czf", dst, "--"}, pathsToBackup...)
	cmd := exec.CommandContext(ctx, tarPath, args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tar failed: %w: %s", err, string(output))
	}

	return nil
}

// setupLogging configures slog to write to both stdout and a timestamped file.
func setupLogging() (*os.File, string, error) {
	stamp := time.Now().Format("20060102-150405")
	logFileName := filepath.Join(homeDir(), fmt.Sprintf("Library-Cleanup-%s.log", stamp))

	lf, err := os.Create(logFileName)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create log file: %w", err)
	}

	handler := slog.NewTextHandler(io.MultiWriter(os.Stdout, lf), &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			// Remove the time attribute for cleaner console output
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})
	slog.SetDefault(slog.New(handler))
	return lf, stamp, nil
}

func printSeparator(w io.Writer) {
	fmt.Fprintln(w, strings.Repeat("-", 60))
}

// Ternary is a utility for conditional expressions.
func Ternary[T any](cond bool, vtrue, vfalse T) T {
	if cond {
		return vtrue
	}
	return vfalse
}
