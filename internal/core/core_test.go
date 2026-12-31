package core

import (
	"io"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNextTime(t *testing.T) {
	paris, _ := time.LoadLocation("Europe/Paris")
	at := func(s string) time.Time { x, _ := time.ParseInLocation("2006-01-02 15:04", s, paris); return x }
	for _, c := range []struct {
		freq, hour   string
		weekday, day int
		from, want   string
	}{
		{"hourly", "00:15", 0, 0, "2026-01-10 10:20", "2026-01-10 11:15"},
		{"6h", "03:00", 0, 0, "2026-01-10 10:20", "2026-01-10 15:00"},
		{"daily", "03:00", 0, 0, "2026-01-10 02:59", "2026-01-10 03:00"},
		{"daily", "03:00", 0, 0, "2026-01-10 03:00", "2026-01-11 03:00"},
		{"weekly", "04:00", 7, 0, "2026-01-10 10:00", "2026-01-11 04:00"}, // Saturday → Sunday
		{"weekly", "04:00", 1, 0, "2026-01-12 04:00", "2026-01-19 04:00"},
		{"monthly", "03:00", 0, 31, "2026-02-01 00:00", "2026-02-28 03:00"},
		{"monthly", "03:00", 0, 15, "2026-12-20 00:00", "2027-01-15 03:00"},
		{"daily", "12:00", 0, 0, "2026-03-28 13:00", "2026-03-29 12:00"}, // switch to daylight saving time
	} {
		if got := nextTime(c.freq, c.hour, c.weekday, c.day, at(c.from)); !got.Equal(at(c.want)) {
			t.Errorf("%s %s from %s: %s instead of %s", c.freq, c.hour, c.from, got, c.want)
		}
	}
}

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		cur, next string
		want      bool
	}{{"0.3.0", "0.3.1", true}, {"0.9.0", "0.10.0", true}, {"v0.4.0", "0.4.0", false}, {"0.4.0-rc1", "0.4.0", true}, {"0.4.0", "0.4.0-rc1", false}, {"0.4.0", "0.3.9", false}, {"0.4.0", "", false}} {
		if newerVersion(c.cur, c.next) != c.want {
			t.Errorf("%s → %s", c.cur, c.next)
		}
	}
}

func TestSameRepo(t *testing.T) {
	if !sameRepo("https://github.com/Example/App.git", "git@github.com:example/app") || !sameRepo("https://token@git.example.com/a/b/", "http://git.example.com/a/b.git") {
		t.Error("equivalent addresses not recognized")
	}
	if sameRepo("https://github.com/example/app", "https://github.com/example/app2") {
		t.Error("different repositories mixed up")
	}
}

func TestNewImage(t *testing.T) {
	for in, want := range map[string]string{"postgres:16-alpine": "postgres:17-alpine", "postgres:16.4": "postgres:17", "registry.example.com/x/postgres:16": "registry.example.com/x/postgres:17"} {
		if got := newImage(in, "postgres", "17"); got != want {
			t.Errorf("%s: %s instead of %s", in, got, want)
		}
	}
}

func TestUpdateURL(t *testing.T) {
	for s, ok := range map[string]bool{"https://example.com/l.json": true, "http://127.0.0.1:9100/l.json": true, "http://localhost/l.json": true, "http://example.com/l.json": false, "http://localhost.example.com/": false, "file:///etc/passwd": false} {
		u, _ := url.Parse(s)
		if (checkUpdateURL(u) == nil) != ok {
			t.Errorf("%s", s)
		}
	}
}

func TestGitOutputLimit(t *testing.T) {
	var b limited
	if _, err := io.Copy(&b, io.LimitReader(zeros{}, 20<<20)); err == nil || !b.full {
		t.Error("unlimited output")
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return len(p), nil }

// The token of an account only goes to the server of that account.
func TestGitTokenTarget(t *testing.T) {
	a := &GitAccount{Provider: "gitea", URL: "https://git.example.com", token: "token"}
	for repo, want := range map[string]bool{"https://git.example.com/a/b": true, "http://git.example.com/a/b": false, "https://git.example.com.evil.test/a": false, "https://evil.test/git.example.com": false, "https://git.example.com:8443/a": false, "": false} {
		if got := strings.Contains(strings.Join(gitEnv(repo, a), " "), "extraHeader"); got != want {
			t.Errorf("%s: %v", repo, got)
		}
	}
}

// The account named in the address goes first, then public access, then the others of the same server.
func TestGitCandidates(t *testing.T) {
	list := []*GitAccount{
		{Name: "Company", URL: "https://github.com", login: "bob"},
		{Name: "Work", URL: "https://github.com", login: "alice"},
		{Name: "alice", URL: "https://gitlab.com", login: "alice"},
	}
	for repo, want := range map[string]string{
		"https://github.com/Alice/app.git":  "Work public Company",
		"https://github.com/company/app":    "Company public Work",
		"https://github.com/someone/app":    "public Company Work",
		"https://gitlab.com/alice/sub/app":  "alice public",
		"https://git.example.com/alice/app": "public",
	} {
		got := []string{}
		for _, a := range candidates(list, repo) {
			if a == nil {
				got = append(got, "public")
			} else {
				got = append(got, a.Name)
			}
		}
		if s := strings.Join(got, " "); s != want {
			t.Errorf("%s: %s", repo, s)
		}
	}
}

func TestIncompatible(t *testing.T) {
	for _, c := range []struct {
		ui, server string
		ok         bool
	}{{"1.0", "1.0", true}, {"1.0", "1.7", true}, {"1.9", "1.10", true}, {"1.1", "1.0", false}, {"1.10", "1.9", false}, {"1.0", "2.0", false}, {"2.0", "1.9", false}, {"", "1.0", false}, {"1.0", "", false}, {"1", "1.0", false}, {"1.0.0", "1.0", false}, {"-1.0", "1.0", false}} {
		if got := Incompatible(c.ui, c.server) == nil; got != c.ok {
			t.Errorf("interface %q, server %q: %v", c.ui, c.server, got)
		}
	}
}

// Just after a release, an answer that is still the previous version does not hide the new one. A withdrawn version does go away.
func TestLateRelease(t *testing.T) {
	at := func(version string, ago time.Duration) *Release {
		p := time.Now().Add(-ago)
		return &Release{Version: version, PublishedAt: &p}
	}
	for _, c := range []struct {
		known *Release
		next  string
		want  bool
	}{
		{at("0.1.2", 5*time.Minute), "0.1.1", true},
		{at("0.1.2", 2*time.Hour), "0.1.1", false},
		{at("0.1.2", 5*time.Minute), "0.1.2", false},
		{at("0.1.2", 5*time.Minute), "0.1.3", false},
		{&Release{Version: "0.1.2"}, "0.1.1", false},
		{nil, "0.1.1", false},
	} {
		if got := lateRelease(c.known, at(c.next, 0)); got != c.want {
			t.Errorf("%+v then %s: %v", c.known, c.next, got)
		}
	}
}
