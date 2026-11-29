package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"veloria/internal/ui/page"
)

func TestSafeDownloadLink(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"https", "https://downloads.example.org/plugin/marker.1.0.zip", "https://downloads.example.org/plugin/marker.1.0.zip"},
		{"http", "http://downloads.example.org/marker.zip", "http://downloads.example.org/marker.zip"},
		{"upper-case scheme", "HTTPS://downloads.example.org/marker.zip", "HTTPS://downloads.example.org/marker.zip"},
		{"query and fragment", "https://example.org/d?f=marker.zip#top", "https://example.org/d?f=marker.zip#top"},

		{"empty", "", ""},
		{"javascript", "javascript:marker", ""},
		{"javascript mixed case", "JavaScript:marker", ""},
		{"javascript with slashes", "javascript://example.org/%0Amarker", ""},
		{"data", "data:text/plain,marker", ""},
		{"vbscript", "vbscript:marker", ""},
		{"file", "file:///etc/hostname", ""},
		{"ftp", "ftp://example.org/marker.zip", ""},
		{"scheme-relative", "//example.org/marker.zip", ""},
		{"relative path", "/downloads/marker.zip", ""},
		{"no host", "https:///marker.zip", ""},
		{"opaque https", "https:example.org/marker.zip", ""},
		{"backslashes", `https:\\example.org\marker.zip`, ""},
		{"leading space", " https://example.org/marker.zip", ""},
		{"leading tab before scheme", "\tjavascript:marker", ""},
		{"tab inside scheme", "java\tscript:marker", ""},
		{"newline in host", "https://exam\nple.org/marker.zip", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SafeDownloadLink(tt.raw))
		})
	}
}

// TestSafeDownloadLink_RenderedAnchor renders the extension page the way the
// plugin and theme handlers do, with the stored link passed through
// SafeDownloadLink first.
func TestSafeDownloadLink_RenderedAnchor(t *testing.T) {
	// The download anchor is the only one on the page that opens in a new
	// tab with rel="noopener".
	downloadRe := regexp.MustCompile(`<a href="([^"]*)"[^>]*target="_blank" rel="noopener">`)

	tests := []struct {
		name     string
		stored   string
		wantHref string // "" means no anchor
	}{
		{"https", "https://downloads.example.org/plugin/marker.1.0.zip", "https://downloads.example.org/plugin/marker.1.0.zip"},
		{"javascript", "javascript:marker", ""},
		{"data", "data:text/plain,marker", ""},
	}
	for _, dsType := range []string{"plugins", "themes"} {
		for _, tt := range tests {
			t.Run(dsType+" "+tt.name, func(t *testing.T) {
				var buf bytes.Buffer
				require.NoError(t, page.Extension(ExtensionData{
					DataSourceType: dsType,
					Name:           "Marker",
					Slug:           "marker",
					Version:        "1.0",
					DownloadLink:   SafeDownloadLink(tt.stored),
				}).Render(context.Background(), &buf))
				out := buf.String()

				m := downloadRe.FindAllStringSubmatch(out, -1)
				if tt.wantHref == "" {
					assert.Empty(t, m)
					assert.NotContains(t, out, "marker</a>")
					assert.NotContains(t, out, tt.stored)
					// The card the link sits in is still rendered.
					assert.Contains(t, out, `>Details</h3>`)
					return
				}
				require.Len(t, m, 1)
				assert.Equal(t, tt.wantHref, html.UnescapeString(m[0][1]))
			})
		}
	}
}

func writeContextFile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file.txt")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func TestReadContextLines_FileAtByteBudget(t *testing.T) {
	data := bytes.Repeat([]byte(strings.Repeat("a", 1023)+"\n"), maxContextBytes/1024)
	require.Len(t, data, maxContextBytes)

	lines, err := ReadContextLines(context.Background(), writeContextFile(t, data), 8192, 2)
	require.NoError(t, err)
	require.Len(t, lines, 3)
	assert.Equal(t, 8192, lines[2].Number)
	assert.True(t, lines[2].IsMatch)

	_, err = ReadContextLines(context.Background(), writeContextFile(t, append(data, 'b')), 8192, 2)
	assert.ErrorIs(t, err, ErrContextTooLarge)
}

func TestReadContextLines_HonoursCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ReadContextLines(ctx, writeContextFile(t, []byte("one\ntwo\n")), 1, 1)
	assert.ErrorIs(t, err, context.Canceled)
}

// contextBoundaryFile lays out a file whose lines 8193-8201 end 543 bytes
// before the byte budget, followed by a line that straddles the budget.
func contextBoundaryFile(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	b.Write(bytes.Repeat([]byte(strings.Repeat("a", 1023)+"\n"), 8191))
	b.WriteString(strings.Repeat("a", 30) + "\n")
	for i := range 9 {
		fmt.Fprintf(&b, "ctx-%d-%s\n", 8193+i, strings.Repeat("x", 40))
	}
	require.Equal(t, 8388065, b.Len())
	b.WriteString(strings.Repeat("b", 1999) + "\n")
	b.WriteString(strings.Repeat("c", 100) + "\n")
	require.Greater(t, b.Len(), maxContextBytes)
	return b.Bytes()
}

func TestReadContextLines_ContextJustInsideBudget(t *testing.T) {
	raw := contextBoundaryFile(t)
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, err := w.Write(raw)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	for name, data := range map[string][]byte{"plain": raw, "gzip": gz.Bytes()} {
		t.Run(name, func(t *testing.T) {
			path := writeContextFile(t, data)

			lines, err := ReadContextLines(context.Background(), path, 8197, 4)
			require.NoError(t, err)
			require.Len(t, lines, 9)
			for i, line := range lines {
				assert.Equal(t, 8193+i, line.Number)
				assert.Equal(t, fmt.Sprintf("ctx-%d-%s", 8193+i, strings.Repeat("x", 40)), line.Text)
			}

			// Line 8202 crosses the budget, so its text is never shown cut short.
			lines, err = ReadContextLines(context.Background(), path, 8198, 4)
			assert.ErrorIs(t, err, ErrContextTooLarge)
			assert.Empty(t, lines)
		})
	}
}
