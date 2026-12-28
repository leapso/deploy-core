package api

import (
	"net/http"
	"strings"

	spec "deploy-core/api"
)

// Embedded interactive documentation (Swagger UI): it works offline. It only shows the
// contract; trying a route requires the API key ("Authorize").
const docsPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Deploy API</title>
<link rel="icon" href="/docs/favicon-32x32.png">
<link rel="stylesheet" href="/docs/swagger-ui.css">
</head>
<body>
<div id="ui"></div>
<script src="/docs/swagger-ui-bundle.js"></script>
<script src="/docs/start.js"></script>
</body>
</html>
`

const docsStart = `SwaggerUIBundle({ url: "/docs/openapi.yaml", dom_id: "#ui", deepLinking: true, docExpansion: "none", filter: true, showExtensions: true, defaultModelsExpandDepth: 0, persistAuthorization: false, validatorUrl: null });
`

func (s *Server) docs(mux *http.ServeMux) {
	send := func(w http.ResponseWriter, kind string, b []byte) {
		h := w.Header()
		h.Set("Content-Type", kind)
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'")
		_, _ = w.Write(b)
	}
	mux.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) { send(w, "text/html; charset=utf-8", []byte(docsPage)) })
	mux.HandleFunc("GET /docs/{file}", func(w http.ResponseWriter, r *http.Request) {
		f := r.PathValue("file")
		switch f {
		case "openapi.yaml":
			send(w, "application/yaml; charset=utf-8", spec.OpenAPI)
			return
		case "start.js":
			send(w, "text/javascript; charset=utf-8", []byte(docsStart))
			return
		case "favicon-32x32.png":
			if b, err := spec.Swagger.ReadFile("swagger/" + f); err == nil {
				send(w, "image/png", b)
				return
			}
		case "swagger-ui-bundle.js", "swagger-ui.css":
			b, err := spec.Swagger.ReadFile("swagger/" + f + ".gz")
			if err == nil && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Cache-Control", "max-age=3600")
				kind := "text/css; charset=utf-8"
				if strings.HasSuffix(f, ".js") {
					kind = "text/javascript; charset=utf-8"
				}
				send(w, kind, b)
				return
			}
		}
		http.NotFound(w, r)
	})
}
