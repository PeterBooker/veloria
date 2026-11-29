package repo

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"veloria/internal/config"
	"veloria/internal/index"
)

// The paginated updates feed can repeat a slug within one batch; duplicates
// must collapse to a single IndexTask or concurrent indexers race on disk.
func TestPrepareUpdatesDeduplicatesSlugs(t *testing.T) {
	t.Parallel()

	store := NewExtensionStore(StoreConfig[*Plugin]{
		Ctx:           context.Background(),
		Config:        &config.Config{DataDir: t.TempDir()},
		Logger:        zap.NewNop(),
		ExtensionType: TypePlugins,
	})

	fetchFn := func() ([]*Plugin, error) {
		return []*Plugin{
			{IndexedExtension: NewIndexedExtension(), Slug: "security-ninja", DownloadLink: "https://example.com/security-ninja.1.0.zip"},
			{IndexedExtension: NewIndexedExtension(), Slug: "akismet", DownloadLink: "https://example.com/akismet.zip"},
			{IndexedExtension: NewIndexedExtension(), Slug: "security-ninja", DownloadLink: "https://example.com/security-ninja.1.1.zip"},
		}, nil
	}

	var saved []string
	saveFn := func(_ *gorm.DB, p *Plugin) error {
		saved = append(saved, p.Slug)
		return nil
	}

	tasks, err := store.PrepareUpdates(fetchFn, saveFn)
	if err != nil {
		t.Fatalf("PrepareUpdates failed: %v", err)
	}

	counts := make(map[string]int)
	for _, task := range tasks {
		counts[task.Slug]++
	}
	if len(tasks) != 2 || counts["security-ninja"] != 1 || counts["akismet"] != 1 {
		t.Errorf("expected one task per unique slug, got %v", counts)
	}
	if len(saved) != 2 {
		t.Errorf("expected duplicate slug to be skipped before saving, saved: %v", saved)
	}
}

// An upstream record whose slug is not a plain name must be dropped before it
// is saved, listed or scheduled: the slug becomes a directory name under the
// data dir. Valid records in the same batch are still processed.
func TestPrepareUpdatesSkipsInvalidSlugs(t *testing.T) {
	t.Parallel()

	invalid := []string{
		".", "..", "", "a/b", `a\b`,
		"x.1700000000", "x.staging", "x.old", "x.lock",
		"a\nb", "it's", strings.Repeat("a", 201),
	}
	valid := []string{"akismet", "wp-super-cache", "my_plugin", "日本語", "%e6%97%a5%e6%9c%ac"}

	core, logs := observer.New(zapcore.WarnLevel)
	store := NewExtensionStore(StoreConfig[*Plugin]{
		Ctx:           context.Background(),
		Config:        &config.Config{DataDir: t.TempDir()},
		Logger:        zap.New(core),
		ExtensionType: TypePlugins,
	})
	var ran []string
	store.indexRunner = func(slug, _ string) (*indexerResult, error) {
		ran = append(ran, slug)
		return nil, context.Canceled
	}

	fetchFn := func() ([]*Plugin, error) {
		var batch []*Plugin
		// Invalid records first and last, so a valid one is reached after them.
		for _, slug := range append(append([]string{}, invalid...), append(valid, "../akismet")...) {
			batch = append(batch, &Plugin{
				IndexedExtension: NewIndexedExtension(),
				Slug:             slug,
				DownloadLink:     "https://example.com/pkg.zip",
			})
		}
		return batch, nil
	}

	var saved []string
	saveFn := func(_ *gorm.DB, p *Plugin) error {
		saved = append(saved, p.Slug)
		return nil
	}

	tasks, err := store.PrepareUpdates(fetchFn, saveFn)
	if err != nil {
		t.Fatalf("PrepareUpdates failed: %v", err)
	}

	var scheduled []string
	for _, task := range tasks {
		scheduled = append(scheduled, task.Slug)
		_ = task.Run()
	}
	if !slices.Equal(scheduled, valid) {
		t.Errorf("scheduled slugs = %q, want %q", scheduled, valid)
	}
	if !slices.Equal(saved, valid) {
		t.Errorf("saved slugs = %q, want %q", saved, valid)
	}
	if !slices.Equal(ran, valid) {
		t.Errorf("index runner received slugs %q, want %q", ran, valid)
	}
	for _, slug := range append(invalid, "../akismet") {
		if store.Exists(slug) {
			t.Errorf("invalid slug %q was added to the store", slug)
		}
	}
	for _, slug := range valid {
		if !store.Exists(slug) {
			t.Errorf("valid slug %q is missing from the store", slug)
		}
	}

	// Each skipped record is logged at warn level with the repo type and a
	// quoted slug, so a newline in the slug cannot start a new log line.
	skipped := logs.FilterMessage("Skipping extension with invalid slug").All()
	if len(skipped) != len(invalid)+1 {
		t.Fatalf("got %d invalid-slug warnings, want %d", len(skipped), len(invalid)+1)
	}
	var logged []string
	for _, entry := range skipped {
		fields := entry.ContextMap()
		if entry.Level != zapcore.WarnLevel || fields["type"] != "plugins" {
			t.Errorf("unexpected log entry: level=%s fields=%v", entry.Level, fields)
		}
		slug, _ := fields["slug"].(string)
		if strings.ContainsAny(slug, "\n\r") {
			t.Errorf("logged slug contains a raw line break: %q", slug)
		}
		logged = append(logged, slug)
	}
	if !slices.Contains(logged, `"a\nb"`) || !slices.Contains(logged, `"it's"`) || !slices.Contains(logged, `".."`) {
		t.Errorf("logged slugs are not quoted as expected: %q", logged)
	}
}

// The store, index and source directories are keyed by slug alone, so a
// record from a second source must not take over a slug another source holds.
func TestPrepareUpdatesSkipsSlugHeldByOtherSource(t *testing.T) {
	t.Parallel()

	core, logs := observer.New(zapcore.WarnLevel)
	store := NewExtensionStore(StoreConfig[*Plugin]{
		Ctx:           context.Background(),
		Config:        &config.Config{DataDir: t.TempDir()},
		Logger:        zap.New(core),
		ExtensionType: TypePlugins,
	})
	original := &Plugin{
		IndexedExtension: NewIndexedExtension(),
		Slug:             "dummy-ext",
		Source:           SourceWordPress,
		DownloadLink:     "https://downloads.wordpress.org/plugin/dummy-ext.1.0.zip",
	}
	store.Set(original.Slug, original)

	var ran []string
	store.indexRunner = func(_, downloadLink string) (*indexerResult, error) {
		ran = append(ran, downloadLink)
		return nil, context.Canceled
	}

	fetchFn := func() ([]*Plugin, error) {
		return []*Plugin{
			{IndexedExtension: NewIndexedExtension(), Slug: "dummy-ext", Source: "other-source.example", DownloadLink: "https://other-source.example/dummy-ext.zip"},
			{IndexedExtension: NewIndexedExtension(), Slug: "dummy-ext", Source: SourceWordPress, DownloadLink: "https://downloads.wordpress.org/plugin/dummy-ext.1.1.zip"},
			{IndexedExtension: NewIndexedExtension(), Slug: "akismet", Source: "other-source.example", DownloadLink: "https://other-source.example/akismet.zip"},
		}, nil
	}

	var saved []string
	saveFn := func(_ *gorm.DB, p *Plugin) error {
		saved = append(saved, p.Source+"/"+p.Slug)
		return nil
	}

	tasks, err := store.PrepareUpdates(fetchFn, saveFn)
	if err != nil {
		t.Fatalf("PrepareUpdates failed: %v", err)
	}
	for _, task := range tasks {
		_ = task.Run()
	}

	wantSaved := []string{"wordpress.org/dummy-ext", "other-source.example/akismet"}
	if !slices.Equal(saved, wantSaved) {
		t.Errorf("saved = %q, want %q", saved, wantSaved)
	}
	wantRan := []string{"https://downloads.wordpress.org/plugin/dummy-ext.1.1.zip", "https://other-source.example/akismet.zip"}
	if !slices.Equal(ran, wantRan) {
		t.Errorf("index runner received %q, want %q", ran, wantRan)
	}
	got, ok := store.Get("dummy-ext")
	if !ok || got.Source != SourceWordPress {
		t.Fatalf("store entry for dummy-ext = %+v, want source %q", got, SourceWordPress)
	}
	if got.GetIndexedExtension() != original.GetIndexedExtension() {
		t.Error("same-source update did not keep the existing index holder")
	}

	conflicts := logs.FilterMessage("Skipping extension whose slug belongs to another source").All()
	if len(conflicts) != 1 {
		t.Fatalf("got %d conflict warnings, want 1", len(conflicts))
	}
	fields := conflicts[0].ContextMap()
	if fields["slug"] != "dummy-ext" || fields["source"] != "other-source.example" || fields["existing_source"] != SourceWordPress {
		t.Errorf("unexpected conflict log fields: %v", fields)
	}
}

// A slug held by another source only in the database (for example a closed
// extension that was unlisted) is reported by saveFn and must be skipped.
func TestPrepareUpdatesSkipsSlugSourceConflictFromSave(t *testing.T) {
	t.Parallel()

	core, logs := observer.New(zapcore.WarnLevel)
	store := NewExtensionStore(StoreConfig[*Plugin]{
		Ctx:           context.Background(),
		Config:        &config.Config{DataDir: t.TempDir()},
		Logger:        zap.New(core),
		ExtensionType: TypePlugins,
	})

	fetchFn := func() ([]*Plugin, error) {
		return []*Plugin{
			{IndexedExtension: NewIndexedExtension(), Slug: "dummy-ext", Source: "other-source.example", DownloadLink: "https://other-source.example/dummy-ext.zip"},
		}, nil
	}
	saveFn := func(_ *gorm.DB, _ *Plugin) error {
		return ErrSlugSourceConflict
	}

	tasks, err := store.PrepareUpdates(fetchFn, saveFn)
	if err != nil {
		t.Fatalf("PrepareUpdates failed: %v", err)
	}
	if len(tasks) != 0 {
		t.Errorf("got %d tasks, want none", len(tasks))
	}
	if store.Exists("dummy-ext") {
		t.Error("conflicting record was added to the store")
	}
	if n := logs.FilterMessage("Skipping extension whose slug belongs to another source").Len(); n != 1 {
		t.Errorf("got %d conflict warnings, want 1", n)
	}
}

func TestCheckSlugSource(t *testing.T) {
	t.Parallel()

	conn := &slugSourceConn{rows: [][2]string{{"dummy-ext", SourceWordPress}}}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sql.OpenDB(conn)}), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	tests := []struct {
		slug, source string
		want         error
	}{
		{"dummy-ext", "other-source.example", ErrSlugSourceConflict},
		{"dummy-ext", SourceWordPress, nil},
		{"akismet", "other-source.example", nil},
	}
	for _, tt := range tests {
		if err := checkSlugSource(db, "plugins", tt.slug, tt.source); !errors.Is(err, tt.want) {
			t.Errorf("checkSlugSource(%q, %q) = %v, want %v", tt.slug, tt.source, err, tt.want)
		}
	}
	if !strings.Contains(conn.query, `FROM "plugins" WHERE slug = $1 AND source <> $2`) {
		t.Errorf("unexpected query: %s", conn.query)
	}
}

// slugSourceConn is a database/sql driver that answers count queries over
// (slug, source) rows, with $1 as the slug and $2 as the excluded source.
type slugSourceConn struct {
	rows  [][2]string
	query string
}

func (c *slugSourceConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *slugSourceConn) Driver() driver.Driver                        { return nil }
func (c *slugSourceConn) Close() error                                 { return nil }
func (c *slugSourceConn) Begin() (driver.Tx, error)                    { return nil, errors.New("not supported") }

func (c *slugSourceConn) Prepare(query string) (driver.Stmt, error) {
	c.query = query
	return slugSourceStmt{c}, nil
}

type slugSourceStmt struct{ c *slugSourceConn }

func (s slugSourceStmt) Close() error  { return nil }
func (s slugSourceStmt) NumInput() int { return -1 }
func (s slugSourceStmt) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.New("not supported")
}

func (s slugSourceStmt) Query(args []driver.Value) (driver.Rows, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("got %d args, want 2", len(args))
	}
	var n int64
	for _, row := range s.c.rows {
		if row[0] == args[0] && row[1] != args[1] {
			n++
		}
	}
	return &countRows{n: n}, nil
}

type countRows struct {
	n    int64
	done bool
}

func (r *countRows) Columns() []string { return []string{"count"} }
func (r *countRows) Close() error      { return nil }
func (r *countRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.n
	return nil
}

// An index on disk whose extension is not in the store is never swapped in, so
// LoadIndexes must release it instead of leaving it mapped.
func TestLoadIndexesReleasesUnusedIndex(t *testing.T) {
	dataDir := t.TempDir()
	sourceDir := filepath.Join(dataDir, "plugins", "source", "orphan")
	indexDir := filepath.Join(dataDir, "plugins", "index", "orphan")
	if err := os.MkdirAll(sourceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "a.php"), []byte("<?php echo 'needle';\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	trigrams := filepath.Join(indexDir, "trigrams")
	index.IndexDirToFile(sourceDir, trigrams, "")

	store := NewExtensionStore(StoreConfig[*Plugin]{
		Ctx:           context.Background(),
		Config:        &config.Config{DataDir: dataDir},
		Logger:        zap.NewNop(),
		ExtensionType: TypePlugins,
	})
	if err := store.LoadIndexes(); err != nil {
		t.Fatal(err)
	}

	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Skipf("no /proc/self/maps: %v", err)
	}
	if n := strings.Count(string(maps), trigrams); n != 0 {
		t.Fatalf("%d mappings of %s remain after LoadIndexes skipped it, want none", n, trigrams)
	}
}

// A corrupt index is deleted so it gets rebuilt, but one that only failed to
// open or map (EMFILE, ENOMEM at startup) may be valid and must be kept.
func TestLoadIndexesDeletesOnlyCorruptIndexes(t *testing.T) {
	dataDir := t.TempDir()
	indexRoot := filepath.Join(dataDir, "plugins", "index")

	corrupt := filepath.Join(indexRoot, "corrupt")
	if err := os.MkdirAll(corrupt, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corrupt, "trigrams"), []byte("not a real index"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A directory opens but cannot be mapped (ENODEV), standing in for a
	// transient open or mmap failure.
	unmappable := filepath.Join(indexRoot, "unmappable")
	if err := os.MkdirAll(filepath.Join(unmappable, "trigrams", "entry"), 0o750); err != nil {
		t.Fatal(err)
	}

	store := NewExtensionStore(StoreConfig[*Plugin]{
		Ctx:           context.Background(),
		Config:        &config.Config{DataDir: dataDir},
		Logger:        zap.NewNop(),
		ExtensionType: TypePlugins,
	})
	if err := store.LoadIndexes(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(corrupt); !os.IsNotExist(err) {
		t.Fatalf("corrupt index directory was kept (stat error %v), want it removed", err)
	}
	if _, err := os.Stat(unmappable); err != nil {
		t.Fatalf("index that failed to map was deleted: %v", err)
	}
}
