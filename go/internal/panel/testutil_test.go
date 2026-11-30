package panel

import (
	"io"
	"net/http"
	"strings"
)

type roundTripFunc func(url string) (int, string)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := f(r.URL.String())
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}
