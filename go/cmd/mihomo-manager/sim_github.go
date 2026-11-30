//go:build simgithub

// Only in binaries built with `-tags simgithub` (go/scripts/simulate-upgrade):
// requests to api.github.com and github.com go to the fake GitHub at
// $MIHOMO_SIM_GITHUB instead. Release builds never contain this file.
package main

import (
	"net/http"
	"net/url"
	"os"
	"strings"
)

type simGithubTransport struct {
	base string
	next http.RoundTripper
}

func (s simGithubTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	u := r.URL.String()
	switch {
	case strings.HasPrefix(u, "https://api.github.com/"):
		u = s.base + "/api/" + strings.TrimPrefix(u, "https://api.github.com/")
	case strings.HasPrefix(u, "https://github.com/"):
		u = s.base + "/gh/" + strings.TrimPrefix(u, "https://github.com/")
	default:
		return s.next.RoundTrip(r)
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return nil, err
	}
	r2 := r.Clone(r.Context())
	r2.URL, r2.Host = parsed, ""
	return s.next.RoundTrip(r2)
}

func init() {
	if base := strings.TrimRight(os.Getenv("MIHOMO_SIM_GITHUB"), "/"); base != "" {
		http.DefaultTransport = simGithubTransport{base: base, next: http.DefaultTransport}
	}
}
