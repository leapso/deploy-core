package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/proxy"
)

// syncProxy reloads Caddy with the domains of the live versions.
func (e *Engine) syncProxy(ctx context.Context) error { return e.syncProxyWithout(ctx, "") }

// removeRoutes removes the domains of a service about to disappear.
func (e *Engine) removeRoutes(ctx context.Context, serviceID string) {
	if err := e.syncProxyWithout(ctx, serviceID); err != nil {
		e.Log.Warn("proxy", "err", err)
	}
}

func (e *Engine) syncProxyWithout(ctx context.Context, skip string) error {
	e.proxyMu.Lock()
	defer e.proxyMu.Unlock()
	projects, err := e.Projects(ctx)
	if err != nil {
		return err
	}
	e.markDirty()
	all := e.containers(ctx)
	routes, nets := []proxy.Route{}, map[string]bool{}
	seen, owners := map[string]bool{}, map[string]string{}
	for _, p := range projects {
		for _, r := range p.Rows {
			if r.ID == skip || r.DeploymentID == "" {
				continue
			}
			f, s := p.deployedFile(r)
			if s == nil || len(s.Deploy.Domains) == 0 {
				continue
			}
			n, _ := p.networkName(f, s.Networks[0])
			for _, d := range s.Deploy.Domains {
				owners[d.Host] = r.ID
			}
			names := []string{}
			for _, c := range serviceContainers(all, r.ID, r.DeploymentID) {
				names = append(names, c.Name)
				if slices.ContainsFunc(c.Networks, func(x dockerx.Endpoint) bool { return x.Network == n }) {
					nets[n] = true
				}
			}
			if len(names) == 0 {
				continue
			}
			for _, d := range s.Deploy.Domains {
				rt := proxy.Route{Host: d.Host, HTTPS: d.HTTPS}
				for _, c := range names {
					rt.Upstreams = append(rt.Upstreams, fmt.Sprintf("%s:%d", c, d.Port))
				}
				if !seen[d.Host] {
					routes = append(routes, rt)
				}
				seen[d.Host] = true
			}
			for _, h := range s.Deploy.Redirects {
				if !seen[h] {
					routes = append(routes, proxy.Route{Host: h, HTTPS: s.Deploy.Domains[0].HTTPS, Redirect: s.Deploy.Domains[0].Host})
				}
				seen[h] = true
			}
		}
	}
	if rt, net := e.interfaceRoute(ctx); rt != nil && !seen[rt.Host] {
		routes = append(routes, *rt)
		nets[net] = true
	}
	e.Obs.setHosts(owners)
	caddy, err := e.Caddy.Container(ctx)
	if err != nil {
		return fmt.Errorf("the Caddy container is not started: %w", err)
	}
	for n := range nets {
		if !caddy.In(n) {
			if err := e.Docker.Connect(ctx, n, caddy.ID, nil); err != nil && !strings.Contains(err.Error(), "already exists") {
				return fmt.Errorf("network %s: %w", n, err)
			}
		}
	}
	return e.Caddy.Load(ctx, routes, e.Instance)
}

// proxyLoop keeps Caddy running and watches the certificates.
func (e *Engine) proxyLoop() {
	wasUp := true
	for {
		err := e.Caddy.Ensure(e.ctx)
		if err == nil {
			err = e.syncProxy(e.ctx)
		}
		if e.ctx.Err() != nil {
			return
		}
		if (err == nil) != wasUp {
			wasUp = err == nil
			if wasUp {
				e.Emit(e.ctx, Event{Type: "proxy.up", Severity: "success", Message: "Caddy is responding again"})
			} else {
				e.Log.Error("proxy", "err", err)
				e.Emit(e.ctx, Event{Type: "proxy.down", Severity: "error", Message: "Caddy is not responding"}, map[string]any{"error": err.Error()})
			}
		}
		if wasUp {
			e.watchCertificates()
		}
		select {
		case <-e.ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func (e *Engine) watchCertificates() {
	list, err := e.Domains(e.ctx)
	if err != nil {
		return
	}
	for _, d := range list {
		if !d.HTTPS {
			continue
		}
		key := "cert:" + d.Domain
		old := e.St.Setting(e.ctx, key, "")
		if old == d.Certificate.Status || d.Certificate.Status == "none" {
			continue
		}
		_ = e.St.SetSetting(e.ctx, key, d.Certificate.Status)
		ev := Event{ProjectID: d.ProjectID, ServiceID: d.ServiceID}
		switch d.Certificate.Status {
		case "valid":
			ev.Type, ev.Severity, ev.Message = "certificate.issued", "success", "Certificate obtained for "+d.Domain
		case "expiring":
			ev.Type, ev.Severity, ev.Message = "certificate.expiring", "warning", "The certificate for "+d.Domain+" expires soon"
		case "expired":
			ev.Type, ev.Severity, ev.Message = "certificate.expired", "error", "The certificate for "+d.Domain+" has expired"
		case "failed":
			ev.Type, ev.Severity, ev.Message = "certificate.failed", "error", "No certificate for "+d.Domain
		default:
			continue
		}
		e.Emit(e.ctx, ev, map[string]any{"domain": d.Domain, "expiresAt": d.Certificate.ExpiresAt, "error": d.Certificate.Error})
	}
}

// --- Reading ---

type Certificate struct {
	Status    string     `json:"status"` // none (without HTTPS or not deployed) | pending | valid | expiring | expired | failed
	Issuer    string     `json:"issuer,omitempty"`
	IssuedAt  *time.Time `json:"issuedAt"`
	ExpiresAt *time.Time `json:"expiresAt"`
	Error     string     `json:"error,omitempty"`
}

type DomainInfo struct {
	Domain      string      `json:"domain"`
	URL         string      `json:"url"`
	HTTPS       bool        `json:"https"`
	Port        int         `json:"port"`
	Redirect    string      `json:"redirectTo,omitempty"`
	Usage       string      `json:"usage"` // service | interface
	ProjectID   string      `json:"projectId,omitempty"`
	ProjectName string      `json:"projectName,omitempty"`
	ServiceID   string      `json:"serviceId,omitempty"`
	ServiceName string      `json:"serviceName,omitempty"`
	Deployed    bool        `json:"deployed"`
	Certificate Certificate `json:"certificate"`
}

func (e *Engine) Domains(ctx context.Context) ([]DomainInfo, error) {
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	out := []DomainInfo{}
	add := func(d DomainInfo) {
		d.URL = siteURL(d.Domain, d.HTTPS)
		d.Certificate = e.certificate(ctx, d.Domain, d.HTTPS && d.Deployed)
		out = append(out, d)
	}
	for _, p := range projects {
		for _, r := range p.ordered() {
			_, dep := p.deployedFile(r)
			live := map[string]bool{}
			if dep != nil && r.Deployed() {
				for _, d := range dep.Deploy.Domains {
					live[d.Host] = true
				}
				for _, h := range dep.Deploy.Redirects {
					live[h] = true
				}
			}
			s := p.Specs[r.Name]
			if r.Removed {
				s = dep
			}
			if s == nil {
				continue
			}
			base := DomainInfo{Usage: "service", ProjectID: p.ID, ProjectName: p.Name, ServiceID: r.ID, ServiceName: r.Name}
			for _, d := range s.Deploy.Domains {
				x := base
				x.Domain, x.HTTPS, x.Port, x.Deployed = d.Host, d.HTTPS, d.Port, live[d.Host]
				add(x)
			}
			for _, h := range s.Deploy.Redirects {
				x := base
				x.Domain, x.HTTPS, x.Port, x.Deployed, x.Redirect = h, s.Deploy.Domains[0].HTTPS, s.Deploy.Domains[0].Port, live[h], s.Deploy.Domains[0].Host
				add(x)
			}
		}
	}
	if rt, _ := e.interfaceRoute(ctx); rt != nil {
		add(DomainInfo{Domain: rt.Host, HTTPS: rt.HTTPS, Usage: "interface", Deployed: true})
	}
	slices.SortFunc(out, func(a, b DomainInfo) int { return strings.Compare(a.Domain, b.Domain) })
	return out, nil
}

func (e *Engine) certificate(ctx context.Context, host string, wanted bool) Certificate {
	if !wanted {
		return Certificate{Status: "none"}
	}
	c, err := e.Caddy.Certificate(ctx, host)
	if err == nil && c.Found {
		out := Certificate{Status: "valid", Issuer: c.Issuer, IssuedAt: &c.IssuedAt, ExpiresAt: &c.ExpiresAt}
		// Caddy renews in the last third: below 10 days, something is stuck.
		if left := time.Until(c.ExpiresAt); left < 0 {
			out.Status = "expired"
		} else if left < 10*24*time.Hour && c.ExpiresAt.Sub(c.IssuedAt) > 20*24*time.Hour {
			out.Status = "expiring"
		}
		if out.Status != "valid" {
			out.Error = e.Obs.certError(ctx, host)
		}
		return out
	}
	if msg := e.Obs.certError(ctx, host); msg != "" {
		return Certificate{Status: "failed", Error: msg}
	}
	return Certificate{Status: "pending"}
}

type DNSRecord struct {
	Type  string `json:"type"` // A | AAAA
	Name  string `json:"name"`
	Value string `json:"value"`
}

type Check struct {
	Status  string `json:"status"` // ok | warning | error | skipped
	Message string `json:"message"`
}

type DomainCheck struct {
	Domain      string      `json:"domain"`
	OK          bool        `json:"ok"`
	DNS         Check       `json:"dns"`
	Port80      Check       `json:"port80"`
	Certificate Check       `json:"certificate"`
	Resolved    []string    `json:"resolvedIps"`
	Expected    []string    `json:"expectedIps"`
	Records     []DNSRecord `json:"records"` // records to create
	Details     Certificate `json:"details"`
}

// CheckDomain checks DNS, port 80 and certificate. Works for a domain not in use yet.
func (e *Engine) CheckDomain(ctx context.Context, host string) (*DomainCheck, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if !compose.HostValid(host) || !strings.Contains(host, ".") {
		return nil, apierr.BadField("domain", "invalid domain")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := &DomainCheck{Domain: host, Resolved: []string{}, Expected: e.PublicIPs(), Records: []DNSRecord{}}
	for _, ip := range c.Expected {
		t := "A"
		if strings.Contains(ip, ":") {
			t = "AAAA"
		}
		c.Records = append(c.Records, DNSRecord{t, host, ip})
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	for _, ip := range ips {
		c.Resolved = append(c.Resolved, ip.IP.String())
	}
	foreign := []string{}
	for _, ip := range c.Resolved {
		if !slices.Contains(c.Expected, ip) {
			foreign = append(foreign, ip)
		}
	}
	switch {
	case err != nil || len(ips) == 0:
		c.DNS = Check{"error", "the domain doesn't exist in the DNS (a new record sometimes takes a few hours)"}
	case len(c.Expected) == 0:
		c.DNS = Check{"warning", "this server's public address is unknown: the DNS can't be compared"}
	case len(foreign) == len(c.Resolved):
		c.DNS = Check{"warning", "the domain points to " + strings.Join(foreign, ", ") + ", not to this server"}
	case len(foreign) > 0:
		c.DNS = Check{"warning", "the domain also points to " + strings.Join(foreign, ", ")}
	default:
		c.DNS = Check{"ok", "the domain points to this server"}
	}
	c.Port80 = Check{"skipped", "to check once the DNS is in place"}
	if len(ips) > 0 {
		c.Port80 = e.checkPort80(ctx, host)
		if c.Port80.Status == "ok" { // the surest proof: the request arrived here
			c.DNS = Check{"ok", "the domain reaches this server"}
		} else if c.DNS.Status == "warning" && len(foreign) == len(c.Resolved) && len(c.Expected) > 0 {
			c.DNS.Status = "error"
		}
	}
	e.Caddy.Forget(host)
	used := false
	if list, err := e.Domains(ctx); err == nil {
		for _, d := range list {
			if d.Domain == host {
				used, c.Details = d.HTTPS && d.Deployed, d.Certificate
			}
		}
	}
	switch {
	case !used:
		c.Details = Certificate{Status: "none"}
		c.Certificate = Check{"skipped", "requested at the first deployment with HTTPS"}
	case c.Details.Status == "valid":
		c.Certificate = Check{"ok", "certificate valid until " + c.Details.ExpiresAt.Format("2006-01-02")}
	case c.Details.Status == "pending":
		c.Certificate = Check{"warning", "request in progress"}
	default:
		c.Certificate = Check{"error", c.Details.Error}
	}
	c.OK = c.DNS.Status == "ok" && c.Port80.Status == "ok" && (c.Certificate.Status == "ok" || c.Certificate.Status == "skipped")
	return c, nil
}

// checkPort80 asks the domain for the identifier of this server. A proxy in front of it
// (Cloudflare…) may send HTTP to HTTPS first: that single redirect is followed.
func (e *Engine) checkPort80(ctx context.Context, host string) Check {
	secure := "https://" + host + proxy.CheckPath
	status, body, to, err := fetchOnce(ctx, "http://"+host+proxy.CheckPath)
	if err != nil {
		return Check{"error", "nothing responds on port 80: open it in the firewall"}
	}
	if status/100 == 3 && to == secure {
		_, body, _, _ = fetchOnce(ctx, secure)
	}
	if body != e.Instance {
		return Check{"error", "another server responds on port 80 for this domain"}
	}
	// A proxy that provides HTTPS but calls this server over HTTP gets the same redirect forever.
	// The final "/" makes it an ordinary address, which goes through the redirect to HTTPS.
	if status, _, to, err = fetchOnce(ctx, secure+"/"); err == nil && status/100 == 3 && to == secure+"/" {
		return Check{"error", "redirect loop: a proxy in front of this server already provides HTTPS, turn HTTPS off for this domain"}
	}
	return Check{"ok", "port 80 is open"}
}

// fetchOnce does not follow redirects: it gives their address. The body is cut short.
func fetchOnce(ctx context.Context, url string) (status int, body, location string, err error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return 0, "", "", err
	}
	cl := &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
	return resp.StatusCode, strings.TrimSpace(string(b)), resp.Header.Get("Location"), nil
}

// acmeError reads a Caddy log line and returns the domain and the Let's Encrypt error.
func acmeError(line string) (host, msg string, ok bool) {
	if !strings.Contains(line, "obtain") && !strings.Contains(line, "renew") && !strings.Contains(line, "challenge") {
		return "", "", false
	}
	var l struct {
		Level      string `json:"level"`
		Logger     string `json:"logger"`
		Msg        string `json:"msg"`
		Identifier string `json:"identifier"`
		Error      string `json:"error"`
		Problem    struct {
			Detail string `json:"detail"`
		} `json:"problem"`
	}
	if json.Unmarshal([]byte(line), &l) != nil || l.Identifier == "" || !strings.HasPrefix(l.Logger, "tls") && !strings.HasPrefix(l.Logger, "http.acme") {
		return "", "", false
	}
	if strings.Contains(l.Msg, "obtained successfully") {
		return l.Identifier, "", true
	}
	if l.Level != "error" {
		return "", "", false
	}
	msg = l.Problem.Detail
	if msg == "" {
		msg = l.Error
	}
	return l.Identifier, short(msg, 500), msg != ""
}
