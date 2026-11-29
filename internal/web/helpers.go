package web

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"veloria/internal/manager"
	searchmodel "veloria/internal/search/model"
)

var gzipMagicHeader = [2]byte{0x1f, 0x8b}

// BuildSearchSummary builds a SearchSummary from a Search record.
// Match counts are read directly from the DB columns populated at search completion.
func BuildSearchSummary(s searchmodel.Search) SearchSummary {
	summary := SearchSummary{Search: s}
	if s.Status == searchmodel.StatusCompleted && s.TotalMatches != nil {
		summary.MatchCount = *s.TotalMatches
		summary.MatchesKnown = true
	}
	return summary
}

// CountTotalMatches counts the total number of matches across all search results.
func CountTotalMatches(results *manager.SearchResponse) int {
	if results == nil {
		return 0
	}

	total := 0
	for _, result := range results.Results {
		total += result.TotalMatches
	}
	return total
}

// BuildDataSourceSummary creates a DataSourceSummary with calculated percentage.
func BuildDataSourceSummary(dsType string, title string, total int, indexed int) DataSourceSummary {
	percent := 0.0
	if total > 0 {
		// Truncate to 2 decimal places so we never round up to 100%.
		percent = math.Floor(float64(indexed)*10000/float64(total)) / 100
	}

	return DataSourceSummary{
		Type:           dsType,
		Title:          title,
		Total:          total,
		Indexed:        indexed,
		IndexedPercent: percent,
	}
}

const maxChartPoints = 500

// BuildChartData serializes values to a JSON array for client-side charting.
// If values exceed maxChartPoints, it downsamples by picking evenly spaced points.
func BuildChartData(values []int64) ChartData {
	if len(values) == 0 {
		return ChartData{}
	}

	var max int64
	for _, v := range values {
		if v > max {
			max = v
		}
	}

	if len(values) > maxChartPoints {
		values = downsample(values, maxChartPoints)
	}

	b, _ := json.Marshal(values)
	return ChartData{
		JSON: string(b),
		Max:  max,
	}
}

// downsample picks n evenly spaced points from values, always including the first and last.
func downsample(values []int64, n int) []int64 {
	result := make([]int64, n)
	last := len(values) - 1
	for i := range n {
		result[i] = values[i*last/(n-1)]
	}
	return result
}

// ParseLargestFiles parses the JSONB largest_files column and returns at most limit entries.
func ParseLargestFiles(data []byte, limit int) []FileStat {
	if len(data) == 0 {
		return nil
	}

	var files []FileStat
	if err := json.Unmarshal(data, &files); err != nil {
		return nil
	}
	if limit > 0 && len(files) > limit {
		files = files[:limit]
	}
	return files
}

// ParseTags parses a JSONB tags column into a map.
func ParseTags(data []byte) map[string]string {
	if len(data) == 0 {
		return nil
	}
	var tags map[string]string
	if err := json.Unmarshal(data, &tags); err != nil {
		return nil
	}
	return tags
}

// SafeDownloadLink returns raw when it is an absolute http or https URL with a
// host, and "" otherwise. Download links come from upstream API records, so
// they are checked here before a template renders them as an href; a link
// with any other scheme is dropped rather than rendered.
func SafeDownloadLink(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	return raw
}

// SafeJoin safely joins a base directory with a relative path, preventing directory traversal.
func SafeJoin(base string, rel string) (string, error) {
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || filepath.IsAbs(clean) {
		return "", fmt.Errorf("invalid path")
	}
	full := filepath.Join(base, clean)
	relPath, err := filepath.Rel(base, full)
	if err != nil || strings.HasPrefix(relPath, "..") {
		return "", fmt.Errorf("invalid path")
	}
	return full, nil
}

const (
	// MaxContextLine is the highest line number the search context page reads
	// up to, matching the start_line cap of the MCP read_file tool.
	MaxContextLine = 500 * 1000
	// maxContextBytes caps the decompressed bytes one context read scans,
	// matching the per-file budget of the MCP grep_file tool.
	maxContextBytes = 8 << 20
)

// ErrContextTooLarge is returned when the requested lines lie beyond the
// bytes ReadContextLines may scan.
var ErrContextTooLarge = errors.New("file too large to show context")

// contextReader stops a scan once ctx is done or more than remaining bytes
// have been read, so a request cannot inflate an unbounded stream.
type contextReader struct {
	ctx       context.Context
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	if c.exceeded {
		return 0, ErrContextTooLarge
	}
	// Reading one byte past the budget tells a file that ends exactly at the
	// budget apart from one that goes on.
	if int64(len(p)) > c.remaining+1 {
		p = p[:c.remaining+1]
	}
	n, err := c.r.Read(p)
	if int64(n) > c.remaining {
		n = int(c.remaining)
		c.remaining = 0
		c.exceeded = true
		return n, ErrContextTooLarge
	}
	c.remaining -= int64(n)
	return n, err
}

// ReadContextLines reads lines around a target line number from a file.
// It transparently handles gzip-compressed source files.
func ReadContextLines(ctx context.Context, path string, lineNumber int, radius int) (lines []SearchContextLine, err error) {
	file, err := os.Open(path) // #nosec G304 -- path is validated by SafePath caller
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := file.Close(); err == nil && cerr != nil {
			err = cerr
		}
	}()

	// Detect gzip by peeking at the first two bytes.
	var r io.Reader = file
	var header [2]byte
	n, _ := io.ReadFull(file, header[:])
	isGzip := n == len(header) && bytes.Equal(header[:], gzipMagicHeader[:])
	if _, serr := file.Seek(0, io.SeekStart); serr != nil {
		return nil, serr
	}
	if isGzip {
		gz, gerr := gzip.NewReader(file)
		if gerr != nil {
			return nil, gerr
		}
		defer func() {
			if cerr := gz.Close(); err == nil && cerr != nil {
				err = cerr
			}
		}()
		r = gz
	}

	start := max(lineNumber-radius, 1)
	end := lineNumber + radius

	cr := &contextReader{ctx: ctx, r: r, remaining: maxContextBytes}
	scanner := bufio.NewScanner(cr)
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		// The bytes left when the budget runs out end mid-line; showing them
		// would present a truncated line as the file's content.
		if atEOF && cr.exceeded && bytes.IndexByte(data, '\n') < 0 {
			return 0, nil, ErrContextTooLarge
		}
		return bufio.ScanLines(data, atEOF)
	})
	current := 0
	for scanner.Scan() {
		current++
		if current < start {
			continue
		}
		lines = append(lines, SearchContextLine{
			Number:  current,
			Text:    scanner.Text(),
			IsMatch: current == lineNumber,
		})
		if current == end {
			return lines, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return lines, nil
}
