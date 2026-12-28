package core

import (
	"slices"
	"strings"
	"testing"
)

const userRules = `*filter
### tuple ### allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 OpenSSH - in
### tuple ### allow tcp 80,443 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### allow tcp 5432 0.0.0.0/0 any 10.0.0.0/8 in comment=6465706c6f79207376635f414243
### tuple ### allow any any 0.0.0.0/0 any 0.0.0.0/0 in_br-+
### tuple ### deny udp 9000:9010 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### allow any 53 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### route:allow tcp 99 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### deny tcp 6000 0.0.0.0/0 any 0.0.0.0/0 in
### tuple ### allow tcp 6000 0.0.0.0/0 any 0.0.0.0/0 in
`

func TestUFWRules(t *testing.T) {
	r := parseTuples(userRules, false)
	if len(r) != 9 || r[0].app != "OpenSSH" || r[2].comment != "deploy svc_ABC" {
		t.Fatalf("%+v", r)
	}
	for _, c := range []struct {
		port        int
		proto, want string
	}{{22, "tcp", "open"}, {443, "tcp", "open"}, {443, "udp", "closed"}, {5432, "tcp", "limited"}, {9005, "udp", "closed"},
		{53, "udp", "open"}, {99, "tcp", "closed"}, {6000, "tcp", "closed"}, {8080, "tcp", "closed"}} {
		if got, _ := portAccess(r, c.port, c.proto, false); got != c.want {
			t.Errorf("%d/%s: %s, expected %s", c.port, c.proto, got, c.want)
		}
	}
	if got, _ := portAccess(r, 8080, "tcp", true); got != "open" {
		t.Error("open by default:", got)
	}
	text := dockerRules(r, false, nil, []string{"br-lan"})
	for _, want := range []string{
		"meta nfproto ipv4 meta l4proto tcp ct original proto-dst { 80, 443 } accept",
		"ip saddr 10.0.0.0/8 meta l4proto tcp ct original proto-dst { 5432 } accept",
		"meta l4proto udp ct original proto-dst { 9000-9010 } drop",
		`iifname "br-*" meta nfproto`, `iifname != "br-lan" iifname "br-*" accept`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing: %s\n%s", want, text)
		}
	}
	if strings.Contains(text, "{ 99 }") {
		t.Error("routing rule picked up")
	}
}

func TestParseSource(t *testing.T) {
	for in, want := range map[string]string{" 203.0.113.10 ": "203.0.113.10", "203.0.113.9/24": "203.0.113.0/24", "2001:db8::1/32": "2001:db8::/32", "any": "", "0.0.0.0/0": "", "1.2.3": "", "1.2.3.4; rm": ""} {
		if got, _ := parseSource(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
	if !slices.Equal(ufwArgs("allow", "tcp", "80", "any"), strings.Fields("allow from any to any port 80 proto tcp")) {
		t.Error("ufwArgs")
	}
}
