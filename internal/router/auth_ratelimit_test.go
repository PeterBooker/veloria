package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func getAuth(h http.Handler, path, remoteAddr string) int {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = remoteAddr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// Each new OAuth flow stores a session row, so the /auth routes are limited
// per address.
func TestAuthRoutesAreRateLimited(t *testing.T) {
	const peer = "203.0.113.9:40000"
	h := newSearchTestRouter(true)

	for i := 1; i <= 20; i++ {
		path := "/auth/atlassian"
		if i%2 == 0 {
			path = "/auth/atlassian/callback"
		}
		if code := getAuth(h, path, peer); code == http.StatusTooManyRequests {
			t.Fatalf("request %d from one address was rate limited, want the first twenty allowed", i)
		}
	}
	if code := getAuth(h, "/auth/atlassian", peer); code != http.StatusTooManyRequests {
		t.Fatalf("21st request in a minute from one address: got HTTP %d, want 429", code)
	}

	if code := getAuth(h, "/auth/atlassian", "198.51.100.7:40000"); code == http.StatusTooManyRequests {
		t.Fatal("a second address was rate limited by the first address's requests")
	}
}

func TestAuthRateLimitCanBeDisabled(t *testing.T) {
	h := newSearchTestRouter(false)
	for i := 1; i <= 30; i++ {
		if code := getAuth(h, "/auth/atlassian", "203.0.113.9:40000"); code == http.StatusTooManyRequests {
			t.Fatalf("request %d was rate limited with rate limiting disabled", i)
		}
	}
}
