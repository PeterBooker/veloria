package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"veloria/internal/config"
	"veloria/internal/service"
	"veloria/internal/web"
)

// newSearchTestRouter builds the real router with no services connected, so the
// search handlers answer 503 themselves and a 429 can only come from a rate
// limiter in front of them.
func newSearchTestRouter(rateLimit bool) http.Handler {
	reg := &service.Registry{}
	return New(RouterDeps{
		Logger:   zap.NewNop(),
		Registry: reg,
		WebDeps:  web.NewDeps(reg, nil, &config.Config{}),
		Options:  Options{HandlerTimeout: 30 * time.Second, RateLimitEnabled: rateLimit},
	})
}

func postSearchForm(h http.Handler, remoteAddr string) int {
	r := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader("term=x&repo=plugins"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = remoteAddr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// The web search form is limited to ten submissions a minute per address,
// like POST /api/v1/search.
func TestWebSearchIsRateLimited(t *testing.T) {
	const peer = "203.0.113.9:40000"
	h := newSearchTestRouter(true)

	for i := 1; i <= 10; i++ {
		if code := postSearchForm(h, peer); code == http.StatusTooManyRequests {
			t.Fatalf("request %d from one address was rate limited, want the first ten allowed", i)
		}
	}
	if code := postSearchForm(h, peer); code != http.StatusTooManyRequests {
		t.Fatalf("eleventh request in a minute from one address: got HTTP %d, want 429", code)
	}

	// The limit is per address.
	if code := postSearchForm(h, "198.51.100.7:40000"); code == http.StatusTooManyRequests {
		t.Fatal("a second address was rate limited by the first address's requests")
	}
}

func TestWebSearchRateLimitCanBeDisabled(t *testing.T) {
	h := newSearchTestRouter(false)
	for i := 1; i <= 15; i++ {
		if code := postSearchForm(h, "203.0.113.9:40000"); code == http.StatusTooManyRequests {
			t.Fatalf("request %d was rate limited with rate limiting disabled", i)
		}
	}
}

func getSearchList(h http.Handler, remoteAddr string, page int) int {
	return getSearchListAt(h, "/searches", remoteAddr, page)
}

func getSearchListAt(h http.Handler, path, remoteAddr string, page int) int {
	r := httptest.NewRequest(http.MethodGet, fmt.Sprintf("%s?page=%d", path, page), nil)
	r.RemoteAddr = remoteAddr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// Paging through the public search list runs a count and an offset query per
// request, so it is limited to sixty pages a minute per address.
func TestSearchListIsRateLimited(t *testing.T) {
	const peer = "203.0.113.9:40000"
	h := newSearchTestRouter(true)

	for i := 1; i <= 60; i++ {
		if code := getSearchList(h, peer, i); code == http.StatusTooManyRequests {
			t.Fatalf("request %d from one address was rate limited, want the first sixty allowed", i)
		}
	}
	if code := getSearchList(h, peer, 61); code != http.StatusTooManyRequests {
		t.Fatalf("request 61 in a minute from one address: got HTTP %d, want 429", code)
	}

	if code := getSearchList(h, "198.51.100.7:40000", 1); code == http.StatusTooManyRequests {
		t.Fatal("a second address was rate limited by the first address's requests")
	}
}

func TestSearchListRateLimitCanBeDisabled(t *testing.T) {
	h := newSearchTestRouter(false)
	for _, path := range []string{"/searches", "/searches/own"} {
		for i := 1; i <= 65; i++ {
			if code := getSearchListAt(h, path, "203.0.113.9:40000", i); code == http.StatusTooManyRequests {
				t.Fatalf("%s request %d was rate limited with rate limiting disabled", path, i)
			}
		}
	}
}

// The own-searches list runs the same count and offset queries per request.
func TestOwnSearchListIsRateLimited(t *testing.T) {
	const peer = "203.0.113.9:40000"
	h := newSearchTestRouter(true)

	for i := 1; i <= 60; i++ {
		if code := getSearchListAt(h, "/searches/own", peer, i); code == http.StatusTooManyRequests {
			t.Fatalf("request %d from one address was rate limited, want the first sixty allowed", i)
		}
	}
	if code := getSearchListAt(h, "/searches/own", peer, 61); code != http.StatusTooManyRequests {
		t.Fatalf("request 61 in a minute from one address: got HTTP %d, want 429", code)
	}

	if code := getSearchListAt(h, "/searches/own", "198.51.100.7:40000", 1); code == http.StatusTooManyRequests {
		t.Fatal("a second address was rate limited by the first address's requests")
	}
}

func TestSearchListsShareOneAllowance(t *testing.T) {
	const peer = "203.0.113.9:40000"
	h := newSearchTestRouter(true)

	for i := 1; i <= 60; i++ {
		getSearchList(h, peer, i)
	}
	if code := getSearchListAt(h, "/searches/own", peer, 1); code != http.StatusTooManyRequests {
		t.Fatalf("/searches/own after sixty /searches requests: got HTTP %d, want 429", code)
	}
}
