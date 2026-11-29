package server

import (
	"net/http/httptest"
	"testing"
)

func TestHTTPSRedirectTargetKeepsManagedHosts(t *testing.T) {
	domains := []string{"veloria.dev", "wpdirectory.net"}
	cases := map[string]string{
		"veloria.dev":        "https://veloria.dev/search/x?q=1",
		"veloria.dev:80":     "https://veloria.dev/search/x?q=1",
		"wpdirectory.net":    "https://wpdirectory.net/search/x?q=1",
		"evil.example":       "https://veloria.dev/search/x?q=1",
		"evil.example:8080":  "https://veloria.dev/search/x?q=1",
		"veloria.dev.evil.x": "https://veloria.dev/search/x?q=1",
	}
	for host, want := range cases {
		req := httptest.NewRequest("GET", "http://placeholder/search/x?q=1", nil)
		req.Host = host
		if got := httpsRedirectTarget(req, domains); got != want {
			t.Errorf("Host %q: got %q, want %q", host, got, want)
		}
	}
}
