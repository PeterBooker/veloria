package search

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"veloria/internal/config"
	"veloria/internal/manager"
	"veloria/internal/repo"
	"veloria/internal/service"
	"veloria/internal/testutil"
	"veloria/internal/web"
)

// newContextFixture lays out a per-type source root the way the indexer
// leaves it mid-run: the processed slug directory beside a raw staging tree
// and an old tree. Only good-plugin is indexed.
func newContextFixture(t *testing.T) *web.Deps {
	t.Helper()

	root := t.TempDir()
	writeSource(t, filepath.Join(root, "good-plugin", "readme.txt"), gzipBytes(t, []byte("alpha\nbeta\ngamma\n")))
	writeSource(t, filepath.Join(root, "evil-plugin.staging", "readme.txt"), []byte("secret-staging\n"))
	writeSource(t, filepath.Join(root, "good-plugin.old", "readme.txt"), []byte("secret-old\n"))

	// Long enough that line 500000 lies past the byte budget of a context read.
	line := strings.Repeat("a", 31) + "\n"
	writeSource(t, filepath.Join(root, "good-plugin", "big.txt"), gzipBytes(t, []byte(strings.Repeat(line, 600000))))

	plugins := &testutil.FakeDataSource{
		TypeVal: repo.TypePlugins,
		ResolveSourceDirFunc: func(slug string) (string, error) {
			if slug != "good-plugin" {
				return "", repo.ErrExtNotFound
			}
			return root, nil
		},
	}
	m, err := manager.NewTestManager(testutil.NopLogger(), []repo.DataSource{plugins})
	require.NoError(t, err)

	reg := &service.Registry{}
	reg.SetManager(m)
	return web.NewDeps(reg, nil, &config.Config{})
}

func writeSource(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write(data)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func getContext(d *web.Deps, file string, line int) string {
	q := url.Values{"repo": {"plugins"}, "slug": {"good-plugin"}, "file": {file}, "line": {strconv.Itoa(line)}}
	r := httptest.NewRequest(http.MethodGet, "/search/00000000-0000-0000-0000-000000000000/context?"+q.Encode(), nil)
	w := httptest.NewRecorder()
	ContextPage(d).ServeHTTP(w, r)
	return w.Body.String()
}

func TestContextPage_ReadsSlugFile(t *testing.T) {
	body := getContext(newContextFixture(t), "good-plugin/readme.txt", 2)
	assert.Contains(t, body, "alpha")
	assert.Contains(t, body, "beta")
	assert.Contains(t, body, "gamma")
}

// ?file= must resolve inside the named slug's processed directory, never in
// a sibling staging or old tree under the same per-type root.
func TestContextPage_RejectsPathsOutsideSlugDir(t *testing.T) {
	d := newContextFixture(t)
	for _, file := range []string{
		"evil-plugin.staging/readme.txt",
		"good-plugin.old/readme.txt",
		"good-plugin/../evil-plugin.staging/readme.txt",
		"readme.txt",
		"good-plugin",
	} {
		t.Run(file, func(t *testing.T) {
			body := getContext(d, file, 1)
			assert.NotContains(t, body, "secret-")
			assert.Contains(t, body, "Invalid file path.")
		})
	}
}

func TestContextPage_RejectsLineAboveCap(t *testing.T) {
	body := getContext(newContextFixture(t), "good-plugin/readme.txt", 500001)
	assert.Contains(t, body, "Invalid line number.")
}

func TestContextPage_StopsAtByteBudget(t *testing.T) {
	body := getContext(newContextFixture(t), "good-plugin/big.txt", 500000)
	assert.NotContains(t, body, "aaaa")
	assert.Contains(t, body, "too far into the file")
}
