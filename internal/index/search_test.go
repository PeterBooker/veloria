package index

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// buildTestIndex indexes n small PHP files that each contain "needle" once,
// laid out the way production stores an extension, and returns the open index
// with its source directory.
func buildTestIndex(t *testing.T, n int) (*Index, string) {
	t.Helper()

	dir := t.TempDir()
	sourceDir := filepath.Join(dir, "repo", "source", "example")
	indexDir := filepath.Join(dir, "repo", "index", "example")
	if err := os.MkdirAll(sourceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		body := fmt.Sprintf("<?php\nfunction needle_%d() {\n\treturn %d;\n}\n", i, i)
		if err := os.WriteFile(filepath.Join(sourceDir, fmt.Sprintf("file%02d.php", i)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	IndexDirToFile(sourceDir, filepath.Join(indexDir, "trigrams"), "")

	idx, err := Open(indexDir)
	if err != nil {
		t.Fatalf("failed to open built index: %v", err)
	}
	t.Cleanup(idx.Close)
	return idx, sourceDir
}

// stepContext reports itself cancelled once Err has been called more than
// allowed times, which makes "cancelled while scanning" deterministic.
type stepContext struct {
	context.Context
	allowed int
	calls   int
}

func (c *stepContext) Err() error {
	c.calls++
	if c.calls > c.allowed {
		return context.Canceled
	}
	return nil
}

// The search deadline must stop a scan between files, not only between
// extensions: once the context is done no further file is visited.
func TestSearchCompiledStopsWhenContextDone(t *testing.T) {
	const files = 20
	idx, sourceDir := buildTestIndex(t, files)

	cs, err := CompileSearch("needle", &SearchOptions{LiteralSearch: true, MaxResults: 1000})
	if err != nil {
		t.Fatal(err)
	}

	// Control: a live context scans every file.
	resp, err := idx.SearchCompiled(context.Background(), cs)
	if err != nil {
		t.Fatal(err)
	}
	if resp.FilesOpened != files || resp.FilesWithMatch != files {
		t.Fatalf("control search opened %d files and matched %d, want %d of each", resp.FilesOpened, resp.FilesWithMatch, files)
	}

	// Cancelled after three files: the fourth check ends the scan.
	const allowed = 3
	ctx := &stepContext{Context: context.Background(), allowed: allowed}
	resp, err = idx.SearchCompiled(ctx, cs)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-scan cancel: got error %v, want context.Canceled (the scan ran on after its context was done)", err)
	}
	if resp != nil {
		t.Fatalf("mid-scan cancel: got a response with %d files opened, want none", resp.FilesOpened)
	}
	if ctx.calls != allowed+1 {
		t.Fatalf("mid-scan cancel: context checked %d times, want %d (the scan must stop at the first failed check)", ctx.calls, allowed+1)
	}

	// Cancelled before the scan: no file is read at all. With the sources
	// gone, a scan that still visited files would skip each unreadable one
	// and report success.
	if err := os.RemoveAll(sourceDir); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	resp, err = idx.SearchCompiled(cancelled, cs)
	if !errors.Is(err, context.Canceled) || resp != nil {
		t.Fatalf("cancelled before scan: got error %v (response nil: %t), want context.Canceled and no response", err, resp == nil)
	}
}

func TestValidateFileFilter(t *testing.T) {
	tests := []struct {
		name    string
		filter  string
		wantErr error // nil with ok=false means "any error"
		ok      bool
	}{
		{name: "empty", filter: "", ok: true},
		{name: "extension", filter: `\.php$`, ok: true},
		{name: "at the limit", filter: strings.Repeat("a", MaxFileFilterLen), ok: true},
		{name: "over the limit", filter: strings.Repeat("a", MaxFileFilterLen+1), wantErr: ErrFileFilterTooLong},
		{name: "does not compile", filter: `\.(php`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateFileFilter(tt.filter)
			switch {
			case tt.ok && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case !tt.ok && err == nil:
				t.Fatal("expected an error")
			case tt.wantErr != nil && !errors.Is(err, tt.wantErr):
				t.Fatalf("got error %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// CompileSearch is the last point every search passes through, so the size
// limits hold there too, whichever handler the request came from.
func TestCompileSearchRejectsOversizedInput(t *testing.T) {
	long := strings.Repeat("a", 256)

	if _, err := CompileSearch(long, nil); !errors.Is(err, ErrPatternTooLong) {
		t.Fatalf("256-byte term: got %v, want ErrPatternTooLong", err)
	}
	if _, err := CompileSearch("needle", &SearchOptions{FileRegexp: long}); !errors.Is(err, ErrFileFilterTooLong) {
		t.Fatalf("256-byte file filter: got %v, want ErrFileFilterTooLong", err)
	}
	if _, err := CompileSearch("needle", &SearchOptions{ExcludeFileRegexp: long}); !errors.Is(err, ErrFileFilterTooLong) {
		t.Fatalf("256-byte exclude filter: got %v, want ErrFileFilterTooLong", err)
	}
	if _, err := CompileSearch(long[:MaxPatternLen], &SearchOptions{FileRegexp: long[:MaxFileFilterLen], ExcludeFileRegexp: long[:MaxFileFilterLen]}); err != nil {
		t.Fatalf("input at the limits: unexpected error %v", err)
	}
}

// complexTerm is 252 bytes, under MaxPatternLen, and valid syntax, but its
// codesearch program would be 89 million instructions and about 18 GiB to
// build.
var complexTerm = strings.Repeat(`\pL{1000}`, 28)

// Web, API and MCP all call ValidatePattern before they take a search slot,
// so a term too complex to compile must be refused there, in either case mode.
func TestValidatePatternRejectsTooComplex(t *testing.T) {
	if len(complexTerm) > MaxPatternLen {
		t.Fatalf("test term is %d bytes, over MaxPatternLen", len(complexTerm))
	}
	for _, term := range []string{complexTerm, `\pL{1000}`, `[α-ω]{1000}[α-ω]{1000}`} {
		if err := ValidatePattern(term); !errors.Is(err, ErrPatternTooComplex) {
			t.Fatalf("ValidatePattern(%.40q): got %v, want ErrPatternTooComplex", term, err)
		}
	}
	for _, term := range []string{`function\s+\w+\(`, `.{1000}`, `\pL+`, `wp_ajax_\w+`} {
		if err := ValidatePattern(term); err != nil {
			t.Fatalf("ValidatePattern(%q): unexpected error %v", term, err)
		}
	}
}

// MCP calls ValidatePattern with no length check of its own, so an oversized
// term must be refused before it is parsed or compiled.
func TestValidatePatternRejectsOversizedBeforeCompiling(t *testing.T) {
	term := strings.Repeat("a", 1<<20)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := ValidatePattern(term)
	runtime.ReadMemStats(&after)

	if !errors.Is(err, ErrPatternTooLong) {
		t.Fatalf("1 MiB term: got %v, want ErrPatternTooLong", err)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 64<<10 {
		t.Fatalf("1 MiB term: ValidatePattern allocated %d bytes, want it refused before parsing or compiling", n)
	}
}

// CompileSearch is the last point every search passes through, so it refuses
// the term too.
func TestCompileSearchRejectsTooComplex(t *testing.T) {
	for _, term := range []string{`\pL{1000}`, complexTerm} {
		for _, ignoreCase := range []bool{true, false} {
			if _, err := CompileSearch(term, &SearchOptions{IgnoreCase: ignoreCase}); !errors.Is(err, ErrPatternTooComplex) {
				t.Fatalf("CompileSearch(%.40q, IgnoreCase=%t): got %v, want ErrPatternTooComplex", term, ignoreCase, err)
			}
		}
	}
}

// The codesearch program is compiled once per search, not once per extension:
// each SearchCompiled call only clones it. With a cancelled context the scan
// does no matching, so what one call allocates is that per-extension setup.
func TestSearchCompiledDoesNotRecompile(t *testing.T) {
	idx, _ := buildTestIndex(t, 3)

	// About 48,000 instructions and 10 MiB to compile.
	cs, err := CompileSearch(`\pL{15}`, &SearchOptions{IgnoreCase: true})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	const calls = 5
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range calls {
		if _, err := idx.SearchCompiled(ctx, cs); !errors.Is(err, context.Canceled) {
			t.Fatalf("got error %v, want context.Canceled", err)
		}
	}
	runtime.ReadMemStats(&after)

	const budget = 2 << 20
	if perCall := (after.TotalAlloc - before.TotalAlloc) / calls; perCall > budget {
		t.Fatalf("SearchCompiled allocated %d bytes per call, want at most %d: it is compiling the program again", perCall, budget)
	}
}

// Every extension scan of one search shares the CompiledSearch, concurrently.
func TestSearchCompiledSharedConcurrently(t *testing.T) {
	const files = 10
	idx, _ := buildTestIndex(t, files)

	cs, err := CompileSearch(`needle_\d+\(\)`, &SearchOptions{IgnoreCase: true})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			resp, err := idx.SearchCompiled(context.Background(), cs)
			if err != nil {
				errs <- err
				return
			}
			if resp.FilesWithMatch != files {
				errs <- fmt.Errorf("matched %d files, want %d", resp.FilesWithMatch, files)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// countMappings returns how many regions of /proc/self/maps and descriptors in
// /proc/self/fd refer to path.
func countMappings(t *testing.T, path string) (maps, fds int) {
	t.Helper()
	b, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Skipf("no /proc/self/maps: %v", err)
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.Contains(line, path) {
			maps++
		}
	}
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if l, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && l == path {
			fds++
		}
	}
	return maps, fds
}

func TestCloseUnmapsIndex(t *testing.T) {
	idx, _ := buildTestIndex(t, 3)
	trigrams := filepath.Join(idx.Dir(), "trigrams")

	// IndexDirToFile can leave its own descriptor of the file open, so only
	// the one the index adds is counted.
	maps, fdsOpen := countMappings(t, trigrams)
	if maps != 1 {
		t.Fatalf("open index: %d mappings of %s, want 1", maps, trigrams)
	}

	idx.Close()

	if maps, fds := countMappings(t, trigrams); maps != 0 || fds != fdsOpen-1 {
		t.Fatalf("closed index: %d mappings and %d of %d fds of %s still held, want no mapping and one fd fewer", maps, fds, fdsOpen, trigrams)
	}
}

// closeOnFirstCheck closes idx the first time the scan checks its context and
// records what is still mapped at that moment.
type closeOnFirstCheck struct {
	context.Context
	t        *testing.T
	idx      *Index
	trigrams string
	closed   bool
	maps     int
}

func (c *closeOnFirstCheck) Err() error {
	if !c.closed {
		c.closed = true
		c.idx.Close()
		c.maps, _ = countMappings(c.t, c.trigrams)
	}
	return nil
}

// A search that is already scanning when the index is closed keeps the
// mapping until it finishes, and the last one out releases it.
func TestCloseDuringSearchReleasesAfterScan(t *testing.T) {
	const files = 5
	idx, _ := buildTestIndex(t, files)
	trigrams := filepath.Join(idx.Dir(), "trigrams")

	cs, err := CompileSearch("needle", &SearchOptions{LiteralSearch: true, MaxResults: 1000})
	if err != nil {
		t.Fatal(err)
	}

	_, fdsOpen := countMappings(t, trigrams)
	ctx := &closeOnFirstCheck{Context: context.Background(), t: t, idx: idx, trigrams: trigrams}
	resp, err := idx.SearchCompiled(ctx, cs)
	if err != nil {
		t.Fatal(err)
	}
	if !ctx.closed {
		t.Fatal("the scan never checked its context")
	}
	if ctx.maps != 1 {
		t.Fatalf("index unmapped while a search was still scanning it (%d mappings)", ctx.maps)
	}
	if resp == nil || resp.FilesWithMatch != files {
		t.Fatalf("in-flight search did not finish its scan: %+v", resp)
	}

	if maps, fds := countMappings(t, trigrams); maps != 0 || fds != fdsOpen-1 {
		t.Fatalf("after the last search: %d mappings and %d of %d fds of %s still held, want no mapping and one fd fewer", maps, fds, fdsOpen, trigrams)
	}

	resp, err = idx.SearchCompiled(context.Background(), cs)
	if err != nil || resp != nil {
		t.Fatalf("search of a closed index: got %+v, %v; want nil, nil", resp, err)
	}
}
