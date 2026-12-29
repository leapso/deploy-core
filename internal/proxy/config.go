// Package proxy drives the Caddy container of the server.
//
// The Caddy configuration (JSON) is fully regenerated from the online services on every
// change, then loaded through the admin API (`POST /load`).
package proxy

import "sort"

// Route = a domain and the service that answers on it.
type Route struct {
	Host      string
	Upstreams []string // "container:port", one per replica
	HTTPS     bool
	Redirect  string // target domain: redirect instead of serving
}

// Global options of the generated configuration.
type Options struct {
	ACMEEmail string // e-mail of the Let's Encrypt account (optional)
	Check     string // response to /.well-known/deploy-check (domain checks)
}

// AdminListen: the admin API only listens on the loopback *of the Caddy container*.
// Services share a network with Caddy but cannot reach it; Deploy gets there through
// `docker exec`.
const AdminListen = "127.0.0.1:2019"

// CheckPath: address served on port 80 to prove that a domain leads here.
const CheckPath = "/.well-known/deploy-check"

// BuildConfig produces the full configuration.
//
//   - "https" (:443): Caddy obtains the certificates and redirects HTTP to HTTPS;
//   - "http" (:80): domain checks, then domains served in clear text.
func BuildConfig(routes []Route, o Options) map[string]any {
	var secure, plain []any
	hosts := []string{}
	routes = append([]Route(nil), routes...)
	sort.SliceStable(routes, func(i, j int) bool { return routes[i].Host < routes[j].Host })
	for _, r := range routes {
		if r.HTTPS {
			secure = append(secure, route(r))
			hosts = append(hosts, r.Host)
		} else {
			plain = append(plain, behindTLS(r)...)
			plain = append(plain, route(r))
		}
	}
	check := map[string]any{
		"match":    []any{map[string]any{"path": []string{CheckPath}}},
		"handle":   []any{map[string]any{"handler": "static_response", "status_code": 200, "body": o.Check}},
		"terminal": true,
	}
	// Unknown domain or deleted service. Caddy puts its HTTPS redirects before this route.
	unknown := map[string]any{"handle": []any{map[string]any{"handler": "static_response", "status_code": 404, "body": "No service at this address.\n",
		"headers": map[string]any{"Content-Type": []string{"text/plain; charset=utf-8"}}}}}
	servers := map[string]any{"http": map[string]any{"listen": []string{":80"}, "routes": append(append([]any{check}, plain...), unknown), "logs": map[string]any{}}}
	if len(secure) > 0 {
		servers["https"] = map[string]any{"listen": []string{":443"}, "routes": append(append([]any{check}, secure...), unknown), "logs": map[string]any{}}
	}
	apps := map[string]any{"http": map[string]any{"servers": servers}}
	if o.ACMEEmail != "" && len(hosts) > 0 {
		apps["tls"] = map[string]any{"automation": map[string]any{"policies": []any{map[string]any{
			"issuers": []any{map[string]any{"module": "acme", "email": o.ACMEEmail}},
		}}}}
	}
	return map[string]any{
		"admin": map[string]any{"listen": AdminListen},
		"apps":  apps,
		// Access logs as JSON on stdout (read from the container logs), the rest on stderr.
		// Without the admin API: Deploy calls it every few seconds.
		"logging": map[string]any{"logs": map[string]any{
			"default": map[string]any{"exclude": []string{"http.log.access", "admin.api"}, "encoder": map[string]any{"format": "json"}},
			"access": map[string]any{
				"writer":  map[string]any{"output": "stdout"},
				"encoder": map[string]any{"format": "json"},
				"include": []string{"http.log.access"},
			},
		}},
	}
}

// behindTLS: without HTTPS here, a proxy in front (Cloudflare…) may provide it. The service has to
// know, for its links and cookies. Only the scheme is taken from the request, never the address.
func behindTLS(r Route) []any {
	if r.Redirect != "" {
		return nil
	}
	x := route(r)
	x["match"] = []any{map[string]any{"host": []string{r.Host}, "header": map[string]any{"X-Forwarded-Proto": []string{"https"}}}}
	x["handle"].([]any)[0].(map[string]any)["headers"] = map[string]any{"request": map[string]any{"set": map[string]any{"X-Forwarded-Proto": []string{"https"}}}}
	return []any{x}
}

func route(r Route) map[string]any {
	var h map[string]any
	if r.Redirect != "" {
		scheme := "http"
		if r.HTTPS {
			scheme = "https"
		}
		h = map[string]any{"handler": "static_response", "status_code": 308,
			"headers": map[string]any{"Location": []string{scheme + "://" + r.Redirect + "{http.request.uri}"}}}
	} else {
		ups := make([]any, 0, len(r.Upstreams))
		for _, u := range r.Upstreams {
			ups = append(ups, map[string]any{"dial": u})
		}
		h = map[string]any{"handler": "reverse_proxy", "upstreams": ups}
		if len(ups) > 1 {
			// A replica that does not respond is set aside and the request goes to another one.
			h["load_balancing"] = map[string]any{"selection_policy": map[string]any{"policy": "round_robin"}, "try_duration": "5s"}
			h["health_checks"] = map[string]any{"passive": map[string]any{"fail_duration": "10s"}}
		}
	}
	return map[string]any{"match": []any{map[string]any{"host": []string{r.Host}}}, "handle": []any{h}, "terminal": true}
}
