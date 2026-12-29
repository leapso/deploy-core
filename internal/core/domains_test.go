package core

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type front func(url string) (status int, location, body string)

func (f front) RoundTrip(r *http.Request) (*http.Response, error) {
	n, to, body := f(r.URL.String())
	if n == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	return &http.Response{StatusCode: n, Header: http.Header{"Location": {to}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestDomainBehindProxy(t *testing.T) {
	const check = "://www.example.com/.well-known/deploy-check"
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	for name, c := range map[string]struct {
		front front
		want  string // start of the message
	}{
		"direct": {func(u string) (int, string, string) {
			if u == "http"+check {
				return 200, "", "srv_1\n"
			}
			return 0, "", ""
		}, "port 80 is open"},
		"proxy that forces HTTPS": {func(u string) (int, string, string) {
			switch u {
			case "http" + check:
				return 301, "https" + check, ""
			case "https" + check:
				return 200, "", "srv_1"
			}
			return 404, "", ""
		}, "port 80 is open"},
		"HTTPS on both sides": {func(u string) (int, string, string) {
			if strings.HasSuffix(u, check) {
				return 200, "", "srv_1"
			}
			return 308, "https" + check + "/", ""
		}, "redirect loop"},
		"another server":          {func(string) (int, string, string) { return 200, "", "hello" }, "another server"},
		"redirect somewhere else": {func(string) (int, string, string) { return 301, "https://example.org/", "" }, "another server"},
		"nothing":                 {func(string) (int, string, string) { return 0, "", "" }, "nothing responds"},
	} {
		http.DefaultTransport = c.front
		if got := (&Engine{Instance: "srv_1"}).checkPort80(context.Background(), "www.example.com"); !strings.HasPrefix(got.Message, c.want) {
			t.Errorf("%s: %q, expected %q", name, got.Message, c.want)
		}
	}
}
