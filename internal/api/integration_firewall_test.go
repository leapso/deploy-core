//go:build integration

package api

import (
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// reach: port 3000 of the server, seen from outside (published on 13000 by the machine's Docker).
func reach(port string) bool {
	c := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := c.Get("http://" + net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return false
	}
	res.Body.Close()
	return true
}

func portOf(f any, port float64, proto string) any {
	for _, p := range list(f, "ports") {
		if num(p, "port") == port && str(p, "protocol") == proto {
			return p
		}
	}
	return nil
}

func TestServerFirewall(t *testing.T) {
	serverOnly(t)
	// A fake SSH server: only its port matters here.
	clean := "ufw --force reset >/dev/null; killall nc 2>/dev/null; sleep 1"
	sh(t, clean+"; docker stop -t 1 gitea >/dev/null; setsid nc -lk -p 22 >/dev/null 2>&1 </dev/null &")
	t.Cleanup(func() { sh(t, clean+"; docker start gitea >/dev/null") })
	time.Sleep(3 * time.Second)
	f := do(t, 200, "GET", "/firewall", nil)
	eq(t, "available", at(f, "available"), true)
	eq(t, "inactive", at(f, "enabled"), false)
	eq(t, "ssh", at(portOf(f, 22, "tcp"), "required"), true)
	eq(t, "caddy", str(portOf(f, 80, "tcp"), "origin"), "proxy")
	eq(t, "deploy", str(portOf(f, 7070, "tcp"), "origin"), "deploy")
	do(t, 409, "PUT", "/firewall/ports", M{"port": 3000, "protocol": "tcp", "access": "open", "sources": []string{}})

	pid := project(t, "Firewall", "services:\n  web:\n    image: traefik/whoami:latest\n    ports: [\"3000:80\"]\n    healthcheck: {disable: true}\n")
	wait(t, do(t, 202, "POST", "/projects/"+pid+"/deploy", M{}), "succeeded")
	svc := str(services(t, pid)["web"], "id")
	eq(t, "without a firewall", reach("13000"), true)

	f = do(t, 200, "PUT", "/firewall", M{"enabled": true, "open": []M{{"port": 80, "protocol": "tcp"}, {"port": 7070, "protocol": "tcp"}}})
	eq(t, "on trial", str(f, "confirmUntil") != "", true)
	do(t, 409, "PUT", "/firewall/ports", M{"port": 3000, "protocol": "tcp", "access": "open", "sources": []string{}})
	f = do(t, 200, "POST", "/firewall/confirm", nil)
	do(t, 409, "POST", "/firewall/confirm", nil)
	eq(t, "ssh stays open", str(portOf(f, 22, "tcp"), "access"), "open")
	eq(t, "service closed", str(portOf(f, 3000, "tcp"), "access"), "closed")
	eq(t, "Docker port closed", reach("13000"), false)
	eq(t, "port 80 open", reach("18080"), true)

	set := func(want int, port int, access string, src ...string) any {
		return do(t, want, "PUT", "/firewall/ports", M{"port": port, "protocol": "tcp", "access": access, "sources": append([]string{}, src...)})
	}
	f = set(200, 3000, "open")
	eq(t, "open", str(portOf(f, 3000, "tcp"), "access"), "open")
	eq(t, "reachable", reach("13000"), true)

	// The port follows the life of the service.
	wait(t, do(t, 202, "POST", "/services/"+svc+"/stop", nil), "succeeded")
	eventually(t, "rule removed on stop", 10*time.Second, func() bool { return !strings.Contains(sh(t, "ufw status"), "3000") })
	f = do(t, 200, "GET", "/firewall", nil)
	eq(t, "will reopen", at(portOf(f, 3000, "tcp"), "reopens"), true)
	wait(t, do(t, 202, "POST", "/services/"+svc+"/start", nil), "succeeded")
	eventually(t, "reopened on start", 10*time.Second, func() bool { return reach("13000") })

	set(200, 3000, "limited", "203.0.113.1", "2001:db8::/32")
	f = do(t, 200, "POST", "/firewall/confirm", nil)
	eq(t, "limited", str(portOf(f, 3000, "tcp"), "access"), "limited")
	eq(t, "other address rejected", reach("13000"), false)
	set(400, 3000, "limited")
	set(400, 3000, "limited", "not an address")
	set(400, 22, "closed")
	set(400, 0, "open")

	// A rule added by hand in ufw also applies to Docker.
	sh(t, "ufw allow 3000,3001/tcp")
	eventually(t, "rule added by hand", 15*time.Second, func() bool { return reach("13000") })
	set(200, 3000, "closed")
	f = do(t, 200, "POST", "/firewall/confirm", nil)
	eq(t, "closed", str(portOf(f, 3000, "tcp"), "access"), "closed")
	eq(t, "the other port of the rule stays open", str(portOf(f, 3001, "tcp"), "access"), "open")
	sh(t, "ufw allow 2990:3010/tcp")
	set(409, 3000, "closed")
	sh(t, "ufw delete allow 2990:3010/tcp")

	// Deleting the service.
	set(200, 3000, "open")
	eq(t, "reopened", reach("13000"), true)
	wait(t, do(t, 202, "DELETE", "/services/"+svc, nil), "succeeded")
	eventually(t, "rule removed on deletion", 10*time.Second, func() bool { return !strings.Contains(sh(t, "ufw status"), "3000") })

	// Access cut by mistake: without confirmation, everything comes back.
	c := http.Client{Timeout: 3 * time.Second}
	if res, err := c.Do(request(t, "PUT", "/firewall/ports", M{"port": 7070, "protocol": "tcp", "access": "limited", "sources": []string{"203.0.113.1"}})); err == nil {
		res.Body.Close()
	}
	fresh := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := fresh.Get(base + "/v1/health")
	if err == nil {
		res.Body.Close()
		t.Error("the API should be cut off")
	}
	eventually(t, "access is back", 60*time.Second, func() bool {
		res, err := fresh.Get(base + "/v1/health")
		if err == nil {
			res.Body.Close()
		}
		return err == nil
	})

	// Stopping Deploy during the trial cancels it too.
	set(200, 80, "closed")
	eq(t, "80 closed", reach("18080"), false)
	sh(t, "pkill deploy-core; sleep 2")
	eventually(t, "80 is back", 30*time.Second, func() bool { return reach("18080") })

	r := do(t, 200, "POST", "/ports/test", M{"host": "127.0.0.1", "ports": []int{80, 9}})
	eq(t, "open test", str(r, "results", 0, "status"), "open")
	eq(t, "refused test", str(r, "results", 1, "status"), "refused")
	do(t, 400, "POST", "/ports/test", M{"host": "", "ports": []int{80}})

	do(t, 200, "PUT", "/firewall", M{"enabled": false, "open": []M{}})
	do(t, 200, "POST", "/firewall/confirm", nil)
	eq(t, "table removed", sh(t, "nft list tables | grep -c 'inet deploy' || true"), "0")
}
