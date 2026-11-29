package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

const resultReadSearchID = "550e8400-e29b-41d4-a716-446655440000"

var resultReadPaths = []string{
	"/search/" + resultReadSearchID + "/extensions",
	"/search/" + resultReadSearchID + "/extension/akismet",
	"/search/" + resultReadSearchID + "/export",
}

func getResultRead(h http.Handler, path, remoteAddr string) int {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = remoteAddr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// The routes that read a stored search result share a limit of sixty requests
// a minute per address.
func TestResultReadsAreRateLimited(t *testing.T) {
	const peer = "203.0.113.9:40000"
	h := newSearchTestRouter(true)

	for i := range 60 {
		path := resultReadPaths[i%len(resultReadPaths)]
		if code := getResultRead(h, path, peer); code == http.StatusTooManyRequests {
			t.Fatalf("request %d (%s) from one address was rate limited, want the first sixty allowed", i+1, path)
		}
	}
	for _, path := range resultReadPaths {
		if code := getResultRead(h, path, peer); code != http.StatusTooManyRequests {
			t.Errorf("%s after sixty result reads in a minute from one address: got HTTP %d, want 429", path, code)
		}
	}

	if code := getResultRead(h, resultReadPaths[0], "198.51.100.7:40000"); code == http.StatusTooManyRequests {
		t.Fatal("a second address was rate limited by the first address's requests")
	}
}

func TestResultReadRateLimitCanBeDisabled(t *testing.T) {
	h := newSearchTestRouter(false)
	for i := range 90 {
		path := resultReadPaths[i%len(resultReadPaths)]
		if code := getResultRead(h, path, "203.0.113.9:40000"); code == http.StatusTooManyRequests {
			t.Fatalf("request %d (%s) was rate limited with rate limiting disabled", i+1, path)
		}
	}
}
