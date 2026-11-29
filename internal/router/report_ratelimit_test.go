package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func postReportForm(h http.Handler, remoteAddr string) int {
	r := httptest.NewRequest(http.MethodPost, "/search/00000000-0000-0000-0000-000000000001/report", strings.NewReader("reason=spam"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = remoteAddr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestReportIsRateLimited(t *testing.T) {
	const peer = "203.0.113.9:40000"
	h := newSearchTestRouter(true)

	for i := 1; i <= 10; i++ {
		if code := postReportForm(h, peer); code == http.StatusTooManyRequests {
			t.Fatalf("report %d from one address was rate limited, want the first ten allowed", i)
		}
	}
	if code := postReportForm(h, peer); code != http.StatusTooManyRequests {
		t.Fatalf("eleventh report in a minute from one address: got HTTP %d, want 429", code)
	}

	if code := postReportForm(h, "198.51.100.7:40000"); code == http.StatusTooManyRequests {
		t.Fatal("a second address was rate limited by the first address's reports")
	}
}

func TestReportRateLimitCanBeDisabled(t *testing.T) {
	h := newSearchTestRouter(false)
	for i := 1; i <= 15; i++ {
		if code := postReportForm(h, "203.0.113.9:40000"); code == http.StatusTooManyRequests {
			t.Fatalf("report %d was rate limited with rate limiting disabled", i)
		}
	}
}
