package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"veloria/internal/cache"
	"veloria/internal/config"
	"veloria/internal/index"
)

const (
	UpdateInterval   = 5 * time.Minute
	IndexTimeout     = 30 * time.Minute
	FullScanInterval = 7 * 24 * time.Hour
	globalMatchCap   = 100_000

	// maxTotalRetries is the ceiling for total retry_count across restarts.
	// Extensions that hit this limit are no longer resumed by ResumeUnindexed,
	// preventing infinite retry loops for permanently broken packages.
	maxTotalRetries = 15
)

// ExtensionType identifies the type of extension store.
type ExtensionType string

const (
	TypePlugins ExtensionType = "plugins"
	TypeThemes  ExtensionType = "themes"
	TypeCores   ExtensionType = "cores"
)

// ValidExtensionType reports whether name is one of the fixed data sources
// (plugins, themes, cores). Every path that accepts a repo name from a client
// checks it with this function, so stored searches and metric labels only
// ever carry one of these values.
func ValidExtensionType(name string) bool {
	switch ExtensionType(name) {
	case TypePlugins, TypeThemes, TypeCores:
		return true
	}
	return false
}

// ExtensionStore is a generic in-memory store for managing WordPress extensions.
// It provides common functionality for loading, indexing, and searching extensions.
type ExtensionStore[T Indexable] struct {
	l        *zap.Logger
	c        *config.Config
	db       *gorm.DB
	ctx      context.Context
	cache    cache.Cache
	api      *APIClient
	repoType ExtensionType
	filesDir string

	// indexRunner runs the index subprocess for one download URL. It is a
	// field so tests can exercise the fallback logic without spawning a process.
	indexRunner func(slug, downloadLink string) (*indexerResult, error)

	// searchLimiter bounds the extension scans running at once. It is shared
	// with the other stores, so the bound holds across all searches.
	searchLimiter *SearchLimiter

	// scanExtension searches one extension's index. It is a field so tests
	// can observe how many scans run at once.
	scanExtension func(ctx context.Context, ext T, cs *index.CompiledSearch) (*index.SearchResponse, error)

	// List holds all loaded extensions, keyed by slug
	List  map[string]T
	Total int

	mu sync.RWMutex
}

// IndexTask represents a single indexing operation ready to execute.
// The Run function contains all the work: invoking the index subcommand,
// opening the resulting index, and swapping it into the repository.
// It returns nil on success or an error describing the failure.
type IndexTask struct {
	ExtensionType ExtensionType
	Slug          string
	Run           func() error
}

// StoreConfig holds configuration for creating a new extension store.
type StoreConfig[T Indexable] struct {
	Ctx           context.Context
	DB            *gorm.DB
	Config        *config.Config
	Logger        *zap.Logger
	Cache         cache.Cache
	API           *APIClient
	ExtensionType ExtensionType

	// SearchLimiter is the scan limiter shared by all stores. When nil the
	// store gets one of its own, sized by Config.SearchConcurrency.
	SearchLimiter *SearchLimiter
}

// NewExtensionStore creates a new generic extension store.
func NewExtensionStore[T Indexable](cfg StoreConfig[T]) *ExtensionStore[T] {
	s := &ExtensionStore[T]{
		l:        cfg.Logger,
		c:        cfg.Config,
		db:       cfg.DB,
		ctx:      cfg.Ctx,
		cache:    cfg.Cache,
		api:      cfg.API,
		repoType: cfg.ExtensionType,
		filesDir: filepath.Join(cfg.Config.DataDir, string(cfg.ExtensionType)),
		List:     make(map[string]T),
	}
	s.indexRunner = s.runIndexer
	s.scanExtension = scanIndexedExtension[T]
	s.searchLimiter = cfg.SearchLimiter
	if s.searchLimiter == nil {
		s.searchLimiter = NewSearchLimiter(cfg.Config.SearchConcurrency)
	}
	return s
}

// scanIndexedExtension searches ext's index with the compiled patterns.
// It returns a nil response when ext has no index.
func scanIndexedExtension[T Indexable](ctx context.Context, ext T, cs *index.CompiledSearch) (*index.SearchResponse, error) {
	ie := ext.GetIndexedExtension()
	if ie == nil {
		return nil, nil
	}
	return ie.SearchCompiled(ctx, cs)
}

// LoadFromDB loads extensions from the database using the provided loader function.
func (r *ExtensionStore[T]) LoadFromDB(loader func(db *gorm.DB) ([]T, error)) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	extensions, err := loader(r.db)
	if err != nil {
		return err
	}

	for _, ext := range extensions {
		r.List[ext.GetSlug()] = ext
	}

	r.Total = len(extensions)
	r.l.Debug("Loaded extensions", zap.Int("count", r.Total), zap.String("type", string(r.repoType)))

	return nil
}

// LoadIndexes loads all existing indexes from disk.
// It handles both the new single-directory layout (slug/) and the legacy
// versioned layout (slug.timestamp/) for backwards compatibility.
func (r *ExtensionStore[T]) LoadIndexes() error {
	indexDir := filepath.Join(r.filesDir, "index")

	dirs, err := os.ReadDir(indexDir)
	if err != nil {
		r.l.Debug("No index directory found", zap.String("type", string(r.repoType)), zap.Error(err))
		return nil
	}

	r.l.Debug("Found existing index directories", zap.Int("count", len(dirs)), zap.String("type", string(r.repoType)))

	// Group directories by slug to handle legacy versioned directories
	type indexInfo struct {
		path      string
		timestamp int64
	}
	slugToIndexes := make(map[string][]indexInfo)

	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}

		name := dir.Name()
		path := filepath.Join(indexDir, name)

		// Parse legacy versioned directory names (slug.timestamp) only when the
		// suffix looks like a real Unix timestamp (prevents core versions like 6.7.1).
		slug := name
		var timestamp int64
		if idx := strings.LastIndex(name, "."); idx > 0 {
			suffix := name[idx+1:]
			if isTimestampSuffix(suffix) {
				if ts, err := strconv.ParseInt(suffix, 10, 64); err == nil {
					slug = name[:idx]
					timestamp = ts
				}
			}
		}

		slugToIndexes[slug] = append(slugToIndexes[slug], indexInfo{
			path:      path,
			timestamp: timestamp,
		})
	}

	var loaded int

	for slug, indexes := range slugToIndexes {
		// Sort by timestamp descending to try latest first
		for i := 0; i < len(indexes)-1; i++ {
			for j := i + 1; j < len(indexes); j++ {
				if indexes[j].timestamp > indexes[i].timestamp {
					indexes[i], indexes[j] = indexes[j], indexes[i]
				}
			}
		}

		// Try to load an index (prefer latest version)
		var loadedIdx *index.Index
		var loadedPath string
		for _, info := range indexes {
			idx, err := index.Open(info.path)
			if err == nil {
				loadedIdx = idx
				loadedPath = info.path
				break
			}
			// Only invalid or missing data is deleted. Other errors (EMFILE,
			// ENOMEM) can hit every index at once, and deleting on them would
			// force a full reindex.
			if !errors.Is(err, index.ErrCorruptIndex) && !errors.Is(err, fs.ErrNotExist) {
				r.l.Error("Failed to open index, skipping", zap.String("path", info.path), zap.Error(err))
				break
			}
			r.l.Warn("Failed to open index, removing", zap.String("path", info.path), zap.Error(err))
			if err := os.RemoveAll(info.path); err != nil {
				r.l.Warn("Failed to remove index", zap.String("path", info.path), zap.Error(err))
			}
		}

		if loadedIdx == nil {
			continue
		}

		// Clean up legacy versioned directories (keep only the non-versioned one)
		canonicalPath := filepath.Join(indexDir, slug)
		for _, info := range indexes {
			if info.path != loadedPath && info.path != canonicalPath {
				r.l.Debug("Removing legacy versioned index", zap.String("path", info.path))
				if err := os.RemoveAll(info.path); err != nil {
					r.l.Warn("Failed to remove legacy index", zap.String("path", info.path), zap.Error(err))
				}
			}
		}

		// Update the extension's index
		if err := r.UpdateIndex(loadedIdx, slug); err != nil {
			r.l.Debug("Skipping index", zap.String("slug", slug), zap.Error(err))
			loadedIdx.Close()
			continue
		}

		loaded++
	}

	r.l.Debug("Loaded indexes", zap.Int("loaded", loaded), zap.Int("total", len(slugToIndexes)), zap.String("type", string(r.repoType)))
	return nil
}

func isTimestampSuffix(s string) bool {
	// Unix timestamps are at least 9 digits since 2001; avoid treating versions like 6.7.1.
	if len(s) < 9 {
		return false
	}
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

// Exists checks if an extension exists in the repository.
func (r *ExtensionStore[T]) Exists(slug string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.List[slug]
	return ok
}

// Get retrieves an extension by slug.
func (r *ExtensionStore[T]) Get(slug string) (T, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ext, ok := r.List[slug]
	return ext, ok
}

// Set adds or updates an extension in the repository.
func (r *ExtensionStore[T]) Set(slug string, ext T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.List[slug] = ext
	r.Total = len(r.List)
}

// Unlist removes an extension from the in-memory list but keeps the DB row.
func (r *ExtensionStore[T]) Unlist(slug string) {
	r.mu.Lock()
	delete(r.List, slug)
	r.Total = len(r.List)
	r.mu.Unlock()
}

// Remove deletes an extension from the in-memory list and the database.
func (r *ExtensionStore[T]) Remove(slug string) {
	r.Unlist(slug)

	col := "slug"
	if r.repoType == TypeCores {
		col = "version"
	}
	var zero T
	r.db.Where(col+" = ?", slug).Delete(&zero)
}

// Stats returns totals for the repository and how many extensions have indexes loaded.
func (r *ExtensionStore[T]) Stats() (total int, indexed int) {
	cacheKey := "stats:" + string(r.repoType)
	if r.cache != nil {
		if v, ok := r.cache.Get(cacheKey); ok {
			pair := v.([2]int)
			return pair[0], pair[1]
		}
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	total = r.Total
	for _, ext := range r.List {
		if ie := ext.GetIndexedExtension(); ie != nil && ie.HasIndex() {
			indexed++
		}
	}

	if r.cache != nil {
		r.cache.Set(cacheKey, [2]int{total, indexed}, 30*time.Second)
	}

	return total, indexed
}

// IndexStatus returns a snapshot of index availability by slug.
func (r *ExtensionStore[T]) IndexStatus() map[string]bool {
	cacheKey := "index_status:" + string(r.repoType)
	if r.cache != nil {
		if v, ok := r.cache.Get(cacheKey); ok {
			return v.(map[string]bool)
		}
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	status := make(map[string]bool, len(r.List))
	for slug, ext := range r.List {
		ie := ext.GetIndexedExtension()
		status[slug] = ie != nil && ie.HasIndex()
	}

	if r.cache != nil {
		r.cache.Set(cacheKey, status, 30*time.Second)
	}

	return status
}

// UpdateIndex updates the index for a specific extension.
func (r *ExtensionStore[T]) UpdateIndex(idx *index.Index, slug string) error {
	r.mu.RLock()
	ext, ok := r.List[slug]
	r.mu.RUnlock()

	if !ok {
		return ErrExtNotFound
	}

	ext.GetIndexedExtension().UpdateIndex(idx)

	// Invalidate cached stats and index status so the next request sees the change.
	if r.cache != nil {
		r.cache.Delete("stats:" + string(r.repoType))
		r.cache.Delete("index_status:" + string(r.repoType))
	}

	return nil
}

// Search searches all extensions for the given term.
// It compiles regex once, snapshots the extension list to minimize lock scope,
// and searches extensions concurrently. Each scan holds a slot of the shared
// SearchLimiter, so concurrent Search calls divide SEARCH_CONCURRENCY between
// them instead of each running that many scans.
// If progressFn is non-nil, it is called after each extension is searched
// with the number of extensions searched so far and the total count.
func (r *ExtensionStore[T]) Search(ctx context.Context, term string, opt *index.SearchOptions, progressFn func(searched, total int)) ([]*SearchResult, int, error) {
	// Compile search patterns once for reuse across all extensions
	cs, err := index.CompileSearch(term, opt)
	if err != nil {
		return nil, 0, err
	}

	// Snapshot the extension list and release the lock quickly.
	// Sort by slug for deterministic iteration order - Go map iteration is
	// randomised, so without sorting the globalMatchCap early-exit could
	// include different extensions on each run.
	r.mu.RLock()
	totalExtensions := r.Total
	extensions := make([]T, 0, len(r.List))
	for _, ext := range r.List {
		if ie := ext.GetIndexedExtension(); ie != nil && ie.HasIndex() {
			extensions = append(extensions, ext)
		}
	}
	r.mu.RUnlock()

	slices.SortFunc(extensions, func(a, b T) int {
		return strings.Compare(a.GetSlug(), b.GetSlug())
	})

	if len(extensions) == 0 {
		return nil, totalExtensions, nil
	}

	var (
		mu           sync.Mutex
		results      []*SearchResult
		totalMatches atomic.Int64
		searched     atomic.Int64
	)

	total := len(extensions)

	// Scans run in parallel, bounded by the limiter shared with every other
	// search in the process.
	sem := r.searchLimiter.slots
	var wg sync.WaitGroup

	for _, ext := range extensions {
		if totalMatches.Load() >= globalMatchCap {
			break
		}
		if ctx.Err() != nil {
			break
		}

		acquired := false
		select {
		case <-ctx.Done():
		case sem <- struct{}{}:
			acquired = true
		}
		if !acquired {
			break
		}

		// The slot belongs to every search in the process, so it must go
		// back on each path that does not hand it to a worker.
		if ctx.Err() != nil || totalMatches.Load() >= globalMatchCap {
			<-sem
			break
		}

		wg.Add(1)
		go func(e T) {
			defer wg.Done()
			defer func() {
				<-sem
				n := int(searched.Add(1))
				if progressFn != nil {
					progressFn(n, total)
				}
			}()
			defer func() {
				if rv := recover(); rv != nil {
					r.l.Error("Panic in search worker",
						zap.String("slug", e.GetSlug()),
						zap.Any("panic", rv),
					)
				}
			}()

			if totalMatches.Load() >= globalMatchCap {
				return
			}

			resp, err := r.scanExtension(ctx, e, cs)
			if err != nil {
				// A scan cut short by the deadline is reported once, by the
				// ctx.Err() check after wg.Wait, not once per worker.
				if ctx.Err() == nil {
					r.l.Warn("Failed to search extension", zap.String("slug", e.GetSlug()), zap.Error(err))
				}
				return
			}
			if resp == nil {
				return
			}

			if len(resp.Matches) > 0 {
				matchCount := int64(0)
				for _, fm := range resp.Matches {
					matchCount += int64(len(fm.Matches))
				}
				totalMatches.Add(matchCount)

				mu.Lock()
				results = append(results, &SearchResult{
					Extension: e,
					Matches:   resp.Matches,
				})
				mu.Unlock()
			}
		}(ext)
	}

	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	return results, totalExtensions, nil
}

// PrepareUpdates fetches pending items, saves them to the database, and returns
// IndexTasks ready for execution by a shared worker pool. The caller is
// responsible for running the tasks with appropriate concurrency control.
func (r *ExtensionStore[T]) PrepareUpdates(fetchFn func() ([]T, error), saveFn func(db *gorm.DB, ext T) error) ([]IndexTask, error) {
	extensions, err := fetchFn()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch %s updates: %w", r.repoType, err)
	}

	if len(extensions) == 0 {
		return nil, nil
	}

	r.l.Info("Preparing extensions for indexing", zap.Int("count", len(extensions)), zap.String("type", string(r.repoType)))

	var tasks []IndexTask
	seen := make(map[string]struct{}, len(extensions))

	for _, ext := range extensions {
		slug := ext.GetSlug()
		// The slug becomes a directory name and a store key; drop anything
		// that is not a plain name before it is saved or scheduled.
		if !ValidSlug(r.repoType, slug) {
			r.l.Warn("Skipping extension with invalid slug", zap.String("type", string(r.repoType)), zap.String("slug", quoteSlug(slug)))
			continue
		}

		// The updates feed is offset-paginated over a live-sorted list, so a
		// slug can repeat across pages; duplicate tasks would run concurrently
		// and race on the staging dir.
		if _, dup := seen[slug]; dup {
			r.l.Warn("Skipping duplicate slug in update batch", zap.String("type", string(r.repoType)), zap.String("slug", slug))
			continue
		}

		downloadLink := ext.GetDownloadLink()
		if downloadLink == "" {
			r.l.Warn("Skipping extension with empty download link", zap.String("type", string(r.repoType)), zap.String("slug", slug))
			continue
		}

		// The store, index and source directories are keyed by slug alone, so
		// a second source for a known slug would take over the first one's.
		if existing, ok := r.Get(slug); ok && existing.GetSource() != ext.GetSource() {
			r.l.Warn("Skipping extension whose slug belongs to another source", zap.String("type", string(r.repoType)), zap.String("slug", slug), zap.String("source", ext.GetSource()), zap.String("existing_source", existing.GetSource()))
			continue
		}

		// Save to database (do this sequentially to avoid DB contention)
		if err := saveFn(r.db, ext); err != nil {
			if errors.Is(err, ErrSlugSourceConflict) {
				r.l.Warn("Skipping extension whose slug belongs to another source", zap.String("type", string(r.repoType)), zap.String("slug", slug), zap.String("source", ext.GetSource()))
				continue
			}
			r.l.Error("Failed to save extension to DB", zap.String("type", string(r.repoType)), zap.String("slug", slug), zap.Error(err))
			continue
		}

		// Reuse existing IndexedExtension when present to preserve locks/index swap.
		if existing, ok := r.Get(slug); ok {
			if existingIE := existing.GetIndexedExtension(); existingIE != nil {
				ext.SetIndexedExtension(existingIE)
			}
		}
		if ext.GetIndexedExtension() == nil {
			ext.SetIndexedExtension(NewIndexedExtension())
		}

		// Add extension to list BEFORE creating task to avoid deadlock
		r.Set(slug, ext)

		// Capture loop variables for closure
		taskExt := ext
		taskSlug := slug
		taskSource := ext.GetSource()

		seen[slug] = struct{}{}
		tasks = append(tasks, r.makeIndexTask(taskExt, taskSlug, taskSource))
	}

	return tasks, nil
}

// checkSlugSource returns ErrSlugSourceConflict when table already has a row
// for slug under a source other than source.
func checkSlugSource(db *gorm.DB, table, slug, source string) error {
	var n int64
	if err := db.Table(table).Where("slug = ? AND source <> ?", slug, source).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return ErrSlugSourceConflict
	}
	return nil
}

// MakeReindexTask creates an IndexTask for re-indexing an already-loaded extension.
// This is used for admin-triggered ad-hoc re-indexing.
func (r *ExtensionStore[T]) MakeReindexTask(ext T) IndexTask {
	return r.makeIndexTask(ext, ext.GetSlug(), ext.GetSource())
}

// makeIndexTask creates an IndexTask that runs the indexer for the given extension.
func (r *ExtensionStore[T]) makeIndexTask(taskExt T, taskSlug, taskSource string) IndexTask {
	return IndexTask{
		ExtensionType: r.repoType,
		Slug:          taskSlug,
		Run: func() error {
			r.l.Info("Indexing extension", zap.String("type", string(r.repoType)), zap.String("slug", taskSlug))

			primaryURL := taskExt.GetDownloadLink()
			result, err := r.indexRunner(taskSlug, primaryURL)
			if err != nil {
				primaryErr := err
				// The wordpress.org fallbacks apply both when the primary URL
				// is gone for good and when it failed on every attempt: a
				// mirror can lose, or serve a broken copy of, a single object
				// while wordpress.org still has it.
				if downloadFailed(err) {
					// Try wordpress.org versioned fallback for mirrored packages.
					fallbackURL := wordpressDownloadURL(r.repoType, taskSlug, taskExt.GetVersion())
					if taskSource == SourceWordPress && fallbackURL != "" && fallbackURL != primaryURL {
						r.l.Info("Primary download failed, trying wordpress.org fallback",
							zap.String("type", string(r.repoType)),
							zap.String("slug", taskSlug),
							zap.String("fallback_url", fallbackURL),
							zap.Error(err),
						)
						result, err = r.indexRunner(taskSlug, fallbackURL)
					}
				}
				if downloadFailed(err) {
					// Try wordpress.org versionless fallback (some plugins only have slug.zip).
					versionlessURL := wordpressDownloadURL(r.repoType, taskSlug, "")
					if taskSource == SourceWordPress && versionlessURL != "" && versionlessURL != primaryURL {
						r.l.Info("Versioned download failed, trying versionless fallback",
							zap.String("type", string(r.repoType)),
							zap.String("slug", taskSlug),
							zap.String("fallback_url", versionlessURL),
							zap.Error(err),
						)
						result, err = r.indexRunner(taskSlug, versionlessURL)
					}
				}
				if err != nil {
					// Only a primary URL that is gone for good closes the
					// extension. A transient primary failure stays retryable
					// even when the fallbacks reported not found, so the
					// mirror is checked again on a later cycle.
					if errors.Is(primaryErr, ErrDownloadNotFound) && errors.Is(err, ErrDownloadNotFound) {
						if taskExt.GetIndexedExtension().HasIndex() {
							r.l.Warn("Download not found, keeping existing index", zap.String("type", string(r.repoType)), zap.String("slug", taskSlug))
						} else {
							r.l.Warn("Download not found, skipping", zap.String("type", string(r.repoType)), zap.String("slug", taskSlug))
							r.Unlist(taskSlug)
						}
						r.markClosed(taskSlug, taskSource)
						return ErrDownloadSkipped
					}
					if errors.Is(primaryErr, ErrDownloadUnavailable) && !errors.Is(err, ErrDownloadUnavailable) {
						err = fmt.Errorf("%w (fallback: %v)", primaryErr, err)
					}
					r.l.Error("Indexer failed", zap.String("slug", taskSlug), zap.Error(err))
					return err
				}
			}

			if result.Stats != nil {
				r.saveExtractStats(taskSlug, taskSource, taskExt.GetName(), result.Stats)
			}

			newIdx, err := index.Open(result.IndexPath)
			if err != nil {
				r.l.Error("Failed to open new index", zap.String("path", result.IndexPath), zap.Error(err))
				return fmt.Errorf("failed to open new index at %s: %w", result.IndexPath, err)
			}

			if err := r.UpdateIndex(newIdx, taskSlug); err != nil {
				newIdx.Close()
				r.l.Error("Failed to update index", zap.String("slug", taskSlug), zap.Error(err))
				return fmt.Errorf("failed to update index for %s: %w", taskSlug, err)
			}

			r.l.Info("Successfully indexed", zap.String("slug", taskSlug))
			return nil
		},
	}
}

// wordpressDownloadURL constructs a direct wordpress.org download URL for
// plugins and themes. Used as a fallback when the AspireCloud mirror 404s.
func wordpressDownloadURL(repoType ExtensionType, slug, version string) string {
	var base string
	switch repoType {
	case TypePlugins:
		base = "https://downloads.wordpress.org/plugin/"
	case TypeThemes:
		base = "https://downloads.wordpress.org/theme/"
	default:
		return ""
	}
	if version == "" {
		return base + slug + ".zip"
	}
	return fmt.Sprintf("%s%s.%s.zip", base, slug, version)
}

// indexerResult contains the output from running the indexer.
type indexerResult struct {
	IndexPath string
	Stats     *ExtractStats
}

// runIndexer executes the "veloria index" subcommand as a subprocess and returns the index path and stats.
func (r *ExtensionStore[T]) runIndexer(slug, downloadLink string) (*indexerResult, error) {
	ctx, cancel := context.WithTimeout(r.ctx, IndexTimeout)
	defer cancel()

	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve executable path: %w", err)
	}

	cmd := exec.CommandContext( // #nosec G204 -- args are from internal DB, not user input
		ctx,
		self,
		"index",
		"--repo="+string(r.repoType),
		"--slug="+slug,
		"--zipurl="+downloadLink,
	)

	return runIndexerCommand(cmd)
}

// indexerOutputLimit bounds how much of the index child's stdout and stderr
// the server keeps. The child's stderr grows with the archive (one log line
// per unreadable directory). Its stdout ends with INDEX_READY, so that marker
// survives even when a long EXTRACT_STATS line is cut.
const indexerOutputLimit = 64 << 10

// runIndexerCommand runs a prepared "veloria index" command and parses its
// stdout markers.
func runIndexerCommand(cmd *exec.Cmd) (*indexerResult, error) {
	stdout := newTailBuffer(indexerOutputLimit)
	stderr := newTailBuffer(indexerOutputLimit)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		return nil, indexerError(err, string(stderr.Bytes()))
	}

	// Parse INDEX_READY:<path> and EXTRACT_STATS:<json> from stdout
	result := &indexerResult{}
	for b := range bytes.Lines(stdout.Bytes()) {
		line := strings.TrimSuffix(string(b), "\n")
		if after, ok := strings.CutPrefix(line, "INDEX_READY:"); ok {
			result.IndexPath = after
		} else if after, ok := strings.CutPrefix(line, "EXTRACT_STATS:"); ok {
			statsJSON := after
			var stats ExtractStats
			if err := json.Unmarshal([]byte(statsJSON), &stats); err == nil {
				result.Stats = &stats
			}
		}
	}

	if result.IndexPath == "" {
		return nil, ErrIndexNotReady
	}

	return result, nil
}

// downloadFailed reports whether err is a download outcome for which another
// URL is worth trying.
func downloadFailed(err error) bool {
	return errors.Is(err, ErrDownloadNotFound) || errors.Is(err, ErrDownloadUnavailable)
}

// indexerError translates a failed "veloria index" run into an error the task
// logic can act on. ExitDownloadNotFound becomes ErrDownloadNotFound and
// ExitDownloadUnavailable becomes ErrDownloadUnavailable with the subprocess
// detail attached; anything else is reported verbatim from stderr.
func indexerError(err error, stderr string) error {
	// Strip the "veloria: error: " prefix that Kong adds to stderr.
	detail := strings.TrimPrefix(strings.TrimSpace(stderr), "veloria: error: ")
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		switch exitErr.ExitCode() {
		case ExitDownloadNotFound:
			return ErrDownloadNotFound
		case ExitDownloadUnavailable:
			return fmt.Errorf("%w: %s", ErrDownloadUnavailable, detail)
		}
	}
	if detail == "" {
		// Killed by the index timeout or a signal: nothing was written to stderr.
		detail = err.Error()
	}
	return errors.New(detail)
}

// markClosed sets ClosedAt for an extension whose download has disappeared.
func (r *ExtensionStore[T]) markClosed(slug, source string) {
	tableName := string(r.repoType)
	identifierCol := "slug"
	if r.repoType == TypeCores {
		identifierCol = "version"
	}

	now := time.Now()
	query := r.db.Table(tableName).Where(identifierCol+" = ?", slug)
	if r.repoType != TypeCores {
		query = query.Where("source = ?", source)
	}
	if err := query.Update("closed_at", now).Error; err != nil {
		r.l.Warn("Failed to mark extension as closed", zap.String("slug", slug), zap.Error(err))
	}
}

// RecordIndexSuccess marks an extension as successfully indexed in the database.
func (r *ExtensionStore[T]) RecordIndexSuccess(slug string) {
	tableName := string(r.repoType)
	identifierCol := "slug"
	if r.repoType == TypeCores {
		identifierCol = "version"
	}

	now := time.Now()
	err := r.db.Table(tableName).
		Where(identifierCol+" = ?", slug).
		Updates(map[string]any{
			"index_status":    "indexed",
			"indexed_at":      now,
			"retry_count":     0,
			"last_attempt_at": now,
		}).Error
	if err != nil {
		r.l.Warn("Failed to record index success", zap.String("slug", slug), zap.Error(err))
	}
}

// RecordIndexFailure increments the retry count and marks an extension as failed.
func (r *ExtensionStore[T]) RecordIndexFailure(slug string) {
	tableName := string(r.repoType)
	identifierCol := "slug"
	if r.repoType == TypeCores {
		identifierCol = "version"
	}

	now := time.Now()
	err := r.db.Table(tableName).
		Where(identifierCol+" = ?", slug).
		Updates(map[string]any{
			"index_status":    "failed",
			"last_attempt_at": now,
			"retry_count":     gorm.Expr("retry_count + 1"),
		}).Error
	if err != nil {
		r.l.Warn("Failed to record index failure", zap.String("slug", slug), zap.Error(err))
	}
}

// updateMetadata updates selected metadata columns for a known extension in the database.
// Used during full scans to refresh metadata without re-indexing.
func (r *ExtensionStore[T]) updateMetadata(slug, source string, updates map[string]any) {
	tableName := string(r.repoType)
	identifierCol := "slug"
	if r.repoType == TypeCores {
		identifierCol = "version"
	}

	query := r.db.Table(tableName).Where(identifierCol+" = ?", slug)
	if r.repoType != TypeCores {
		query = query.Where("source = ?", source)
	}

	if err := query.Updates(updates).Error; err != nil {
		r.l.Warn("Failed to update extension metadata", zap.String("slug", slug), zap.Error(err))
		return
	}

	if r.cache != nil {
		r.cache.Delete("stats:" + string(r.repoType))
		r.cache.Delete("largest:" + string(r.repoType) + ":total_size")
		r.cache.Delete("largest:" + string(r.repoType) + ":file_count")
	}
}

// saveExtractStats saves extraction statistics to the database for the given extension.
func (r *ExtensionStore[T]) saveExtractStats(slug, source, name string, stats *ExtractStats) {
	tableName := string(r.repoType)
	identifierCol := "slug"
	if r.repoType == TypeCores {
		identifierCol = "version"
	}

	query := r.db.Table(tableName).Where(identifierCol+" = ?", slug)
	// Plugins and themes have a source column; cores do not.
	if r.repoType != TypeCores {
		query = query.Where("source = ?", source)
	}

	err := query.Updates(map[string]any{
		"file_count":    stats.FileCount,
		"total_size":    stats.TotalSize,
		"largest_files": stats.LargestFiles,
	}).Error

	if err != nil {
		r.l.Error("Failed to save extract stats", zap.String("slug", slug), zap.Error(err))
	}

	r.saveLargestRepoFiles(slug, name, stats.LargestFiles)
}

// saveLargestRepoFiles replaces the largest_repo_files rows for a given extension.
func (r *ExtensionStore[T]) saveLargestRepoFiles(slug, name string, files []*FileStat) {
	repoType := string(r.repoType)

	// Remove old entries for this extension.
	if err := r.db.Table("largest_repo_files").
		Where("repo_type = ? AND slug = ?", repoType, slug).
		Delete(nil).Error; err != nil {
		r.l.Error("Failed to delete old largest_repo_files", zap.String("slug", slug), zap.Error(err))
		return
	}

	if len(files) == 0 {
		return
	}

	// Batch insert new entries.
	rows := make([]map[string]any, len(files))
	for i, f := range files {
		rows[i] = map[string]any{
			"repo_type": repoType,
			"slug":      slug,
			"name":      name,
			"path":      f.Path,
			"size":      f.Size,
		}
	}

	if err := r.db.Table("largest_repo_files").Create(rows).Error; err != nil {
		r.l.Error("Failed to insert largest_repo_files", zap.String("slug", slug), zap.Error(err))
	}
}

// ResumeUnindexed returns IndexTasks for extensions that are in memory (loaded
// from DB) but don't have an index on disk, plus extensions that previously
// failed indexing and are due for a retry.
func (r *ExtensionStore[T]) ResumeUnindexed() []IndexTask {
	// Query DB for closed extensions so we skip them entirely.
	// These have permanently-missing downloads and would just produce warn spam.
	closedSet := r.closedSlugs()

	r.mu.RLock()
	seen := make(map[string]bool)
	var unindexed []T
	for _, ext := range r.List {
		slug := ext.GetSlug()
		if closedSet[slug] {
			continue
		}
		ie := ext.GetIndexedExtension()
		if (ie == nil || !ie.HasIndex()) && ext.GetDownloadLink() != "" {
			unindexed = append(unindexed, ext)
			seen[slug] = true
		}
	}
	r.mu.RUnlock()

	// Also resume stale failures from DB: extensions that exceeded maxRetries
	// but whose last attempt was more than 24 hours ago.
	// Exclude closed extensions and those that have hit the max total retry ceiling.
	var staleFailedSlugs []string
	identifierCol := "slug"
	if r.repoType == TypeCores {
		identifierCol = "version"
	}
	r.db.Table(string(r.repoType)).
		Where("index_status = ? AND retry_count >= ? AND retry_count < ? AND last_attempt_at < ? AND closed_at IS NULL",
			"failed", 3, maxTotalRetries, time.Now().Add(-24*time.Hour)).
		Pluck(identifierCol, &staleFailedSlugs)

	for _, slug := range staleFailedSlugs {
		if seen[slug] {
			continue
		}
		r.mu.RLock()
		ext, ok := r.List[slug]
		r.mu.RUnlock()
		if ok && ext.GetDownloadLink() != "" {
			unindexed = append(unindexed, ext)
			seen[slug] = true
		}
	}

	if len(unindexed) == 0 {
		return nil
	}

	r.l.Info("Resuming unindexed extensions", zap.Int("count", len(unindexed)), zap.String("type", string(r.repoType)))

	var tasks []IndexTask
	for _, ext := range unindexed {
		taskExt := ext
		taskSlug := ext.GetSlug()
		taskSource := ext.GetSource()

		tasks = append(tasks, r.makeIndexTask(taskExt, taskSlug, taskSource))
	}

	return tasks
}

// closedSlugs returns the set of slugs with closed_at IS NOT NULL for this repo type.
func (r *ExtensionStore[T]) closedSlugs() map[string]bool {
	identifierCol := "slug"
	if r.repoType == TypeCores {
		identifierCol = "version"
	}
	var slugs []string
	r.db.Table(string(r.repoType)).
		Where("closed_at IS NOT NULL").
		Pluck(identifierCol, &slugs)
	m := make(map[string]bool, len(slugs))
	for _, s := range slugs {
		m[s] = true
	}
	return m
}

// GetAll returns all extensions as a slice.
func (r *ExtensionStore[T]) GetAll() []T {
	r.mu.RLock()
	defer r.mu.RUnlock()

	result := make([]T, 0, len(r.List))
	for _, ext := range r.List {
		result = append(result, ext)
	}
	return result
}

// Type returns the extension type.
func (r *ExtensionStore[T]) Type() ExtensionType {
	return r.repoType
}

// GetExtension retrieves an extension by slug, returning it as the Extension interface.
func (r *ExtensionStore[T]) GetExtension(slug string) (Extension, bool) {
	ext, ok := r.Get(slug)
	if !ok {
		var zero T
		return zero, false
	}
	return ext, true
}

// MakeReindexTaskBySlug creates an IndexTask for re-indexing an extension by slug.
// Returns false if the extension is not found.
func (r *ExtensionStore[T]) MakeReindexTaskBySlug(slug string) (IndexTask, bool) {
	ext, ok := r.Get(slug)
	if !ok {
		return IndexTask{}, false
	}
	return r.MakeReindexTask(ext), true
}

// ResolveSourceDir returns the parent directory of the extension's source files.
func (r *ExtensionStore[T]) ResolveSourceDir(slug string) (string, error) {
	ext, ok := r.Get(slug)
	if !ok {
		return "", ErrExtNotFound
	}
	ie := ext.GetIndexedExtension()
	if ie == nil {
		return "", ErrNoIndex
	}
	idx := ie.GetIndex()
	if idx == nil {
		return "", ErrNoIndex
	}
	return filepath.Dir(idx.SourceDir()), nil
}
