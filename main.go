package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/errgroup"
)

// App holds the application's dependencies and state.
type App struct {
	logger     zerolog.Logger
	stdin      io.Reader
	stdout     io.Writer
	apply      bool
	noBackup   bool
	targetDir  string
	topN       int
	configFile string
}

// cleanupTarget defines a location to be considered for cleanup.
type cleanupTarget struct {
	Path         string `json:"path"`
	Description  string `json:"description"`
	ContentsOnly bool   `json:"contents_only"` // if true, delete only contents (keep dir)
	DefaultClean bool   `json:"default_clean"` // default action for the prompt
	Size         int64  `json:"-"`             // populated concurrently
	mu           sync.Mutex
}

func main() {
	// Setup and parse flags
	apply := flag.Bool("apply", false, "Perform deletions (default: dry-run)")
	noBackup := flag.Bool("no-backup", false, "Skip creating a .tgz backup before deletion")
	targetDir := flag.String("target", defaultLibrary(), "Target Library directory")
	topN := flag.Int("top", 20, "Show top N items in Caches/Logs")
	tui := flag.Bool("tui", false, "Enable interactive TUI mode")
	configFile := flag.String("config", "config.json", "Path to the configuration file")
	flag.Parse()

	logFile, stamp, err := setupLogging()
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to set up logging")
	}
	defer logFile.Close()

	app := &App{
		logger:     log.Logger, // Use the globally configured logger
		stdin:      os.Stdin,
		stdout:     os.Stdout,
		apply:      *apply,
		noBackup:   *noBackup,
		targetDir:  *targetDir,
		topN:       *topN,
		configFile: *configFile,
	}

	if *tui {
		selectedTargets := runTUI(app)
		// Create a main context for the application
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		log.Info().Msgf("macOS Library Cleanup (Go) | %s", time.Now().Format(time.RFC1123))
		log.Info().
			Str("target", app.targetDir).
			Str("mode", Ternary(app.apply, "APPLY", "DRY-RUN")).
			Str("log", logFile.Name()).
			Msg("Starting run (TUI mode)")

		if len(selectedTargets) == 0 {
			app.logger.Info().Msg("Nothing selected for Library cleanup in TUI. Exiting.")
			return
		}

		// Offer to empty the Trash
		app.emptyTrash(ctx)

		app.logPlan(selectedTargets)

		// Handle backup
		var backupPath string
		if !app.noBackup {
			backupPath = filepath.Join(homeDir(), fmt.Sprintf("Library-Cleanup-Backup-%s.tgz", stamp))
			if app.confirm(fmt.Sprintf("Create a compressed backup at: %s?", backupPath), true) {
				if err := createTarBackup(ctx, backupPath, selectedTargets); err != nil {
					app.logger.Warn().Err(err).Msg("Backup failed, skipping.")
				} else {
					size, _ := dirSize(ctx, backupPath)
					app.logger.Info().Str("path", backupPath).Str("size", formatBytes(size)).Msg("Backup created")
				}
			} else {
				app.logger.Info().Msg("Skipping backup at user request.")
			}
		} else {
			app.logger.Info().Msg("Backup disabled via --no-backup.")
		}
		printSeparator(app.stdout)

		// Execute deletion
		if app.apply {
			if app.confirm("Proceed with deletion of Library items?", true) {
				app.executePlan(ctx, selectedTargets)
				app.logger.Info().Msg("Cleanup of Library items complete.")
			} else {
				app.logger.Info().Msg("Deletion of Library items canceled.")
			}
		} else {
			app.logger.Info().Msg("Dry-run complete. Re-run with --apply when ready.")
		}
		printSeparator(app.stdout)

		// Post-cleanup size check
		app.logger.Info().Msg("Post-cleanup size check (may match pre-clean in dry-run):")
		// Recalculate sizes for the selected targets to show their final state
		app.calculateAllSizes(ctx, selectedTargets)
		for _, t := range selectedTargets {
			if exists(t.Path) {
				app.logger.Info().Str("path", t.Description).Str("size", formatBytes(t.Size)).Msg("Final size")
			}
		}

		log.Info().Str("report", logFile.Name()).Msg("Cleanup finished.")
		return
	}

	// Create a main context for the application
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	log.Info().Msgf("macOS Library Cleanup (Go) | %s", time.Now().Format(time.RFC1123))
	log.Info().
		Str("target", app.targetDir).
		Str("mode", Ternary(app.apply, "APPLY", "DRY-RUN")).
		Str("log", logFile.Name()).
		Msg("Starting run")

	if err := app.Run(ctx, stamp); err != nil {
		log.Fatal().Err(err).Msg("Application failed")
	}

	log.Info().Str("report", logFile.Name()).Msg("Cleanup finished.")
}

// Run executes the main logic of the cleanup tool.
func (a *App) Run(ctx context.Context, stamp string) error {
	if runtime.GOOS != "darwin" {
		return errors.New("this tool is intended for macOS (Darwin)")
	}
	if fi, err := os.Stat(a.targetDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("target not found or not a directory: %s", a.targetDir)
	}

	targets, err := a.getCleanupTargets()
	if err != nil {
		return err
	}

	a.logger.Info().Msg("Performing initial size scan (concurrent)...")
	a.calculateAllSizes(ctx, targets)
	for _, t := range targets {
		if t.Size > 0 {
			a.logger.Info().Str("path", t.Description).Str("size", formatBytes(t.Size)).Msg("Initial size")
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
		a.logger.Info().Msg("Nothing selected for Library cleanup. Exiting.")
		return nil
	}

	a.logPlan(plan)

	// Handle backup
	var backupPath string
	if !a.noBackup {
		backupPath = filepath.Join(homeDir(), fmt.Sprintf("Library-Cleanup-Backup-%s.tgz", stamp))
		if a.confirm(fmt.Sprintf("Create a compressed backup at: %s?", backupPath), true) {
			if err := createTarBackup(ctx, backupPath, plan); err != nil {
				a.logger.Warn().Err(err).Msg("Backup failed, skipping.")
			} else {
				size, _ := dirSize(ctx, backupPath)
				a.logger.Info().Str("path", backupPath).Str("size", formatBytes(size)).Msg("Backup created")
			}
		} else {
			a.logger.Info().Msg("Skipping backup at user request.")
		}
	} else {
		a.logger.Info().Msg("Backup disabled via --no-backup.")
	}
	printSeparator(a.stdout)

	// Execute deletion
	if a.apply {
		if a.confirm("Proceed with deletion of Library items?", true) {
			a.executePlan(ctx, plan)
			a.logger.Info().Msg("Cleanup of Library items complete.")
		} else {
			a.logger.Info().Msg("Deletion of Library items canceled.")
		}
	} else {
		a.logger.Info().Msg("Dry-run complete. Re-run with --apply when ready.")
	}
	printSeparator(a.stdout)

	// Post-cleanup size check
	a.logger.Info().Msg("Post-cleanup size check (may match pre-clean in dry-run):")
	a.calculateAllSizes(ctx, targets) // Recalculate sizes
	for _, t := range targets {
		if exists(t.Path) {
			a.logger.Info().Str("path", t.Description).Str("size", formatBytes(t.Size)).Msg("Final size")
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
			a.logger.Info().Str("path", trashPath).Msg("Emptying Trash...")
			if err := a.deleteDirContents(trashPath); err != nil {
				a.logger.Error().Err(err).Msg("Failed to empty Trash")
			} else {
				a.logger.Info().Msg("Trash has been emptied.")
			}
		} else {
			a.logger.Info().Str("path", trashPath).Msg("Dry-run: Would have emptied the Trash.")
		}
	}
}

// getCleanupTargets defines all potential items for cleanup.
func (a *App) getCleanupTargets() ([]*cleanupTarget, error) {
	targets, err := a.getCleanupTargetsFromConfig()
	if err != nil {
		return nil, err
	}

	// Dynamically find Firefox caches
	firefoxProfiles := filepath.Join(homeDir(), "Library", "Application Support", "Firefox", "Profiles")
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
	return targets, nil
}

func (a *App) getCleanupTargetsFromConfig() ([]*cleanupTarget, error) {
	configFile, err := os.Open(a.configFile)
	if err != nil {
		if os.IsNotExist(err) {
			a.logger.Info().Str("path", a.configFile).Msg("Config file not found, creating a default one.")
			return a.createDefaultConfig()
		}
		return nil, fmt.Errorf("failed to open config file: %w", err)
	}
	defer configFile.Close()

	var targets []*cleanupTarget
	decoder := json.NewDecoder(configFile)
	if err := decoder.Decode(&targets); err != nil {
		return nil, fmt.Errorf("failed to decode config file: %w", err)
	}

	h := homeDir()
	for _, t := range targets {
		if strings.HasPrefix(t.Path, "~") {
			t.Path = filepath.Join(h, t.Path[1:])
		}
	}

	return targets, nil
}

func (a *App) createDefaultConfig() ([]*cleanupTarget, error) {
	targets := []*cleanupTarget{
		{Path: "~/Library/Caches", Description: "System Caches", ContentsOnly: true, DefaultClean: true},
		{Path: "~/Library/Logs", Description: "System Logs", ContentsOnly: true, DefaultClean: true},
		{Path: "~/Library/Developer/Xcode/DerivedData", Description: "Xcode DerivedData", DefaultClean: false},
		{Path: "~/Library/Developer/Xcode/Archives", Description: "Xcode Archives", DefaultClean: false},
		{Path: "~/Library/Developer/CoreSimulator/Caches", Description: "Simulator Caches", DefaultClean: false},
		{Path: "~/Library/Application Support/MobileSync/Backup", Description: "iOS Backups", DefaultClean: false},
		{Path: "~/Library/Application Support/Spotify/PersistentCache", Description: "Spotify Cache", DefaultClean: true},
		{Path: "~/Library/Application Support/Code/Cache", Description: "VSCode Cache", DefaultClean: true},
		{Path: "~/Library/Application Support/Code/CachedData", Description: "VSCode User Data Cache", DefaultClean: true},
		{Path: "~/Library/Application Support/Google/Chrome/Default/Code Cache", Description: "Chrome Code Cache", DefaultClean: true},
		{Path: "/private/var/tmp", Description: "Temporary Files", ContentsOnly: true, DefaultClean: false},
		{Path: "~/Library/Application Support/CrashReporter", Description: "Crash Reports", ContentsOnly: true, DefaultClean: false},
		{Path: "/private/var/log", Description: "System Logs (private)", ContentsOnly: true, DefaultClean: false},
	}

	file, err := os.Create(a.configFile)
	if err != nil {
		return nil, fmt.Errorf("failed to create default config file: %w", err)
	}
	defer file.Close()

	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "    ")
	if err := encoder.Encode(targets); err != nil {
		return nil, fmt.Errorf("failed to write default config file: %w", err)
	}

	h := homeDir()
	for _, t := range targets {
		if strings.HasPrefix(t.Path, "~") {
			t.Path = filepath.Join(h, t.Path[1:])
		}
	}

	return targets, nil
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
				a.logger.Warn().Err(err).Str("path", target.Path).Msg("Could not calculate size")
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
	a.logger.Info().Msg("Items queued for deletion:")
	for _, t := range plan {
		evt := a.logger.Info()
		if t.ContentsOnly {
			evt.Bool("contentsOnly", true)
		}
		evt.Msgf("  - Queued: %s", t.Path)
	}
	printSeparator(a.stdout)
}

// executePlan performs the file deletions concurrently.
func (a *App) executePlan(ctx context.Context, plan []*cleanupTarget) {
	g, _ := errgroup.WithContext(ctx) // Re-using ctx, but new group
	for _, t := range plan {
		target := t
		g.Go(func() error {
			var err error
			if target.ContentsOnly {
				err = a.deleteDirContents(target.Path)
			} else {
				err = os.RemoveAll(target.Path)
			}
			if err != nil {
				a.logger.Error().Err(err).Str("path", target.Path).Msg("Deletion failed")
			} else {
				a.logger.Info().Str("path", target.Path).Msg("Deleted")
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

// dirSize calculates directory size using a simple, serial walk.
// This is much simpler and often faster than a complex concurrent walk
// due to the removal of synchronization overhead.
func dirSize(ctx context.Context, path string) (int64, error) {
	var total int64
	err := filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		// First, check for context cancellation.
		if err := ctx.Err(); err != nil {
			return err
		}

		// Handle errors from WalkDir (e.g., permission denied)
		if err != nil {
			// Don't stop the whole walk for a single unreadable file/dir
			if os.IsPermission(err) {
				return nil // Skip this entry
			}
			return err
		}

		// We only care about regular files
		if !d.Type().IsRegular() {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			// File might have been deleted between WalkDir and Info
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}

		// No atomic needed, as filepath.WalkDir is serial.
		total += info.Size()
		return nil
	})

	return total, err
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
		a.logger.Warn().Err(err).Str("dir", dir).Msg("Could not read directory for top items")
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
			// Use our new, simpler dirSize
			size, err := dirSize(gCtx, p)
			if err != nil {
				// Log and continue, don't fail the whole group
				a.logger.Debug().Err(err).Str("path", p).Msg("Skipping item in top list")
				return nil
			}
			if gCtx.Err() == nil { // Don't send if context is already canceled
				items <- item{name: p, size: size}
			}
			return nil
		})
	}

	err = g.Wait()
	if err != nil {
		// Only log if it's not a cancellation error, which we expect
		if !errors.Is(err, context.Canceled) {
			a.logger.Warn().Err(err).Str("dir", dir).Msg("Error occurred while listing top children")
		}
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

	a.logger.Info().Msgf("Top %d items in: %s", a.topN, dir)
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

// deleteDirContents is now a method on App to access its logger.
func (a *App) deleteDirContents(dir string) error {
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
				a.logger.Warn().Err(err).Str("path", path).Msg("Failed to delete item, continuing...")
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
	baseDir := homeDir() // Backup paths relative to $HOME
	for _, t := range plan {
		p, err := filepath.Rel(baseDir, t.Path)
		if err != nil {
			p = t.Path // Fallback to absolute path if not relative
		}

		if t.ContentsOnly {
			entries, err := os.ReadDir(t.Path)
			if err != nil {
				continue // Skip if unreadable
			}
			for _, e := range entries {
				pathsToBackup = append(pathsToBackup, filepath.Join(p, e.Name()))
			}
		} else {
			pathsToBackup = append(pathsToBackup, p)
		}
	}

	if len(pathsToBackup) == 0 {
		return errors.New("nothing to back up")
	}

	// Use exec.CommandContext to allow cancellation
	// Run tar from the home directory to get relative paths in the archive
	args := append([]string{"-czf", dst, "--"}, pathsToBackup...)
	cmd := exec.CommandContext(ctx, tarPath, args...)
	cmd.Dir = baseDir // Crucial: run tar from $HOME

	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tar failed: %w: %s", err, string(output))
	}

	return nil
}

// setupLogging configures zerolog to write to both console and a timestamped file.
func setupLogging() (*os.File, string, error) {
	stamp := time.Now().Format("20060102-150405")
	logFileName := filepath.Join(homeDir(), fmt.Sprintf("Library-Cleanup-%s.log", stamp))

	lf, err := os.Create(logFileName)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create log file: %w", err)
	}

	// Create a pretty console writer
	consoleWriter := zerolog.ConsoleWriter{
		Out:        os.Stdout,
		TimeFormat: time.Kitchen,
	}

	// Create a multi-level writer
	// Console gets human-readable output
	// File gets JSON output for machine parsing
	writer := zerolog.MultiLevelWriter(consoleWriter, lf)

	// Configure the global logger
	log.Logger = zerolog.New(writer).With().Timestamp().Logger()
	zerolog.SetGlobalLevel(zerolog.InfoLevel) // Set default level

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
