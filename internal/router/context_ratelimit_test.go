package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func getSearchContext(h http.Handler, remoteAddr string) int {
	r := httptest.NewRequest(http.MethodGet, "/search/00000000-0000-0000-0000-000000000000/context?repo=plugins&slug=a&file=a/b&line=1", nil)
	r.RemoteAddr = remoteAddr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestSearchContextIsRateLimited(t *testing.T) {
	const peer = "203.0.113.9:40000"
	h := newSearchTestRouter(true)

	for i := 1; i <= 60; i++ {
		if code := getSearchContext(h, peer); code == http.StatusTooManyRequests {
			t.Fatalf("request %d from one address was rate limited, want the first sixty allowed", i)
		}
	}
	if code := getSearchContext(h, peer); code != http.StatusTooManyRequests {
		t.Fatalf("request 61 in a minute from one address: got HTTP %d, want 429", code)
	}

	if code := getSearchContext(h, "198.51.100.7:40000"); code == http.StatusTooManyRequests {
		t.Fatal("a second address was rate limited by the first address's requests")
	}
}

func TestSearchContextRateLimitCanBeDisabled(t *testing.T) {
	h := newSearchTestRouter(false)
	for i := 1; i <= 70; i++ {
		if code := getSearchContext(h, "203.0.113.9:40000"); code == http.StatusTooManyRequests {
			t.Fatalf("request %d was rate limited with rate limiting disabled", i)
		}
	}
}
