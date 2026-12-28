// Package api exposes the engine over HTTP: REST API, SSE streams, WebSocket terminal and
// documentation. The contract is described in api/openapi.yaml; contract_test.go checks
// that both say the same thing.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	spec "deploy-core/api"
	"deploy-core/internal/apierr"
	"deploy-core/internal/core"
	"deploy-core/internal/store"
)

type Options struct {
	CORSOrigins []string // empty: no other site can call the API from a browser
	Docs        bool     // serves the interactive documentation on /docs
}

type Server struct {
	e    *core.Engine
	opts Options
	log  *slog.Logger
}

func New(e *core.Engine, o Options, log *slog.Logger) *Server { return &Server{e, o, log} }

// Route = one line of the contract. In and Out are used to check it.
type Route struct {
	Method, Path string
	Open         bool   // without a key
	Stable       bool   // accepted from any version of the interface
	Query        string // accepted parameters, separated by spaces
	In, Out      any
	Status       int // normal response (0: 200)
	handler      func(s *Server, c *call) (any, error)
}

// contractHeader: contract the calling interface was built for. A client that does not send it is not checked.
const contractHeader = "X-Deploy-Contract"

// call = a request being handled.
type call struct {
	w      http.ResponseWriter
	r      *http.Request
	route  *Route
	status int
	err    error // first invalid parameter
}

// done: the response has already been written (stream, file).
type done struct{}

func (c *call) ctx() context.Context    { return c.r.Context() }
func (c *call) path(name string) string { return c.r.PathValue(name) }
func (c *call) fail(field, f string, a ...any) {
	if c.err == nil {
		c.err = apierr.BadField(field, f, a...)
	}
}

func (c *call) q(name string) string {
	if !slices.Contains(strings.Fields(c.route.Query), name) {
		panic("undeclared parameter: " + name)
	}
	return strings.TrimSpace(c.r.URL.Query().Get(name))
}

// list accepts "a,b" and the repeated parameter.
func (c *call) list(name string) []string {
	_ = c.q(name)
	out := []string{}
	for _, v := range c.r.URL.Query()[name] {
		for _, x := range strings.Split(v, ",") {
			if x = strings.TrimSpace(x); x != "" {
				out = append(out, x)
			}
		}
	}
	return out
}

func (c *call) flag(name string) bool {
	switch c.q(name) {
	case "", "false", "0":
		return false
	case "true", "1":
		return true
	}
	c.fail(name, "true or false expected")
	return false
}

func (c *call) num(name string, def, lo, hi int) int {
	v := c.q(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		c.fail(name, "number between %d and %d expected", lo, hi)
		return def
	}
	return n
}

func (c *call) date(name string) *time.Time {
	v := c.q(name)
	if v == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		c.fail(name, "RFC 3339 date expected (2026-01-31T12:00:00Z)")
		return nil
	}
	t = t.UTC()
	return &t
}

const (
	maxBody     = 5 << 20
	maxHook     = 25 << 20 // maximum size of a GitHub push
	bodyTime    = time.Minute
	refusedTime = 2 * time.Second
)

// reader returns the request body, limited in size. The receive deadline set by protect
// must be lifted once the body is read, otherwise it would cut long responses.
func (c *call) reader(limit int64) (body io.Reader, done func()) {
	return http.MaxBytesReader(c.w, c.r.Body, limit), func() {
		_ = http.NewResponseController(c.w).SetReadDeadline(time.Time{})
	}
}

// body reads the JSON received. An unknown field is rejected: a typo does not go unnoticed.
func (c *call) body(v any) error {
	r, end := c.reader(maxBody)
	defer end()
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	err := d.Decode(v)
	if err == nil {
		if _, err = d.Token(); err == io.EOF {
			return nil
		}
		err = errors.New("content after the JSON")
	}
	var te *json.UnmarshalTypeError
	var se *json.SyntaxError
	var me *http.MaxBytesError
	switch {
	case errors.Is(err, io.EOF):
		return errNoBody
	case errors.As(err, &te) && te.Field != "":
		return apierr.BadField(te.Field, "invalid type")
	case errors.As(err, &me):
		return apierr.New(413, "too_large", "request too large")
	case errors.As(err, &se), errors.Is(err, io.ErrUnexpectedEOF):
		return apierr.New(400, "invalid_json", "unreadable JSON")
	}
	if f, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return apierr.BadField(strings.Trim(f, `"`), "unknown field")
	}
	return apierr.New(400, "invalid_json", "invalid JSON")
}

// errNoBody is shared: Details is filled so that fail never modifies it.
var errNoBody = &apierr.Error{Status: 400, Code: "invalid_json", Message: "JSON body expected", Details: []apierr.Field{}}

type localKey struct{}

// LocalConn marks connections of the Unix socket: its permissions restrict it to the
// administrator of the machine, so it needs no key.
func LocalConn(ctx context.Context, c net.Conn) context.Context {
	if _, ok := c.(*net.UnixConn); ok {
		return context.WithValue(ctx, localKey{}, true)
	}
	return ctx
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for i := range Routes {
		rt := &Routes[i]
		mux.HandleFunc(rt.Method+" /v1"+rt.Path, func(w http.ResponseWriter, r *http.Request) { s.serve(rt, w, r) })
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
			q := r.Clone(r.Context())
			q.Method = m
			if _, p := mux.Handler(q); m != r.Method && p != "/" && p != "" {
				s.fail(w, r, apierr.New(405, "method_not_allowed", "method %s not accepted here", r.Method))
				return
			}
		}
		s.fail(w, r, apierr.NotFound("route"))
	})
	if s.opts.Docs {
		s.docs(mux)
	}
	return s.protect(s.cors(mux))
}

func (s *Server) serve(rt *Route, w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if !rt.Open && !s.authorized(r) {
		hurry(w, r)
		w.Header().Set("WWW-Authenticate", "Bearer")
		s.fail(w, r, apierr.New(401, "unauthorized", "missing or invalid API key"))
		return
	}
	if a := r.Header.Get("X-Deploy-Actor"); a != "" && !rt.Open {
		if d, err := url.QueryUnescape(a); err == nil {
			a = d
		}
		if len(a) > 200 {
			a = a[:200]
		}
		r = r.WithContext(core.WithActor(r.Context(), strings.ToValidUTF8(a, "")))
	}
	// Checked by Deploy at every request: a change of version on either side is seen at once.
	if v := r.Header.Get(contractHeader); v != "" {
		if err := core.Incompatible(v, spec.Contract); err != nil && !rt.Stable {
			hurry(w, r)
			s.fail(w, r, err)
			return
		}
		r = r.WithContext(core.WithContract(r.Context(), v))
	}
	c := &call{w: w, r: r, route: rt, status: rt.Status}
	out, err := rt.handler(s, c)
	if err == nil && c.err != nil {
		err = c.err
	}
	if err != nil {
		if r.Context().Err() == nil {
			s.fail(w, r, err)
		}
		return
	}
	s.log.Debug("http", "method", r.Method, "path", logPath(r), "ms", time.Since(start).Milliseconds())
	if _, ok := out.(done); ok {
		return
	}
	if c.status == 0 {
		c.status = 200
	}
	if out == nil {
		w.WriteHeader(204)
		return
	}
	writeJSON(w, c.status, out)
}

func (s *Server) authorized(r *http.Request) bool {
	if r.Context().Value(localKey{}) != nil {
		return true
	}
	k, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || k == "" {
		return false
	}
	valid, err := s.e.St.CheckAPIKey(r.Context(), strings.TrimSpace(k))
	return err == nil && valid
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status = 500
		b, _ = json.Marshal(internalError())
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apierr.Error
	if !errors.As(err, &ae) {
		switch {
		case errors.Is(err, store.ErrNotFound):
			ae = apierr.NotFound("item")
		case s.e.DockerError() != nil:
			ae = apierr.Unavailable("docker_unavailable", "Docker is not responding")
		default:
			ae = internalError()
		}
		s.log.Error("http", "method", r.Method, "path", logPath(r), "err", err)
	}
	if ae.Details == nil {
		ae.Details = []apierr.Field{}
	}
	writeJSON(w, ae.Status, ae)
}

// internalError says nothing about the cause: it is in the logs of Deploy.
func internalError() *apierr.Error {
	return &apierr.Error{Status: 500, Code: "internal_error", Message: "internal error: details are in the Deploy logs", Details: []apierr.Field{}}
}

// logPath masks the token of a webhook: it is worth a key.
func logPath(r *http.Request) string {
	if t := r.PathValue("token"); t != "" {
		return strings.Replace(r.URL.Path, t, "…", 1)
	}
	return r.URL.Path
}

// hurry: the request is rejected, the rest of its body is not awaited.
func hurry(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(refusedTime))
	}
}

// protect wraps every request: common headers, body receive deadline (a slow client
// does not hold a connection open) and unexpected errors.
func (s *Server) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.ContentLength != 0 {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyTime))
		}
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.Error("panic", "path", logPath(r), "err", fmt.Sprint(v), "stack", string(debug.Stack()))
				writeJSON(w, 500, internalError())
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) cors(next http.Handler) http.Handler {
	if len(s.opts.CORSOrigins) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o := r.Header.Get("Origin")
		if o != "" && (slices.Contains(s.opts.CORSOrigins, "*") || slices.Contains(s.opts.CORSOrigins, o)) {
			h := w.Header()
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Origin", o)
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Deploy-Actor, X-Deploy-Contract, Last-Event-ID")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
			h.Set("Access-Control-Max-Age", "600")
			if r.Method == "OPTIONS" {
				w.WriteHeader(204)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// --- Server-Sent Events ---

type sse struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func newSSE(w http.ResponseWriter) *sse {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	s := &sse{w, http.NewResponseController(w)}
	_ = s.rc.Flush()
	return s
}

func (s *sse) send(event, id string, v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	if id != "" {
		id = "id: " + id + "\n"
	}
	_ = s.rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if _, err := fmt.Fprintf(s.w, "event: %s\n%sdata: %s\n\n", event, id, b); err != nil {
		return false
	}
	return s.rc.Flush() == nil
}

// relay forwards a bus topic until the client leaves. each returns false to stop.
func relay(ctx context.Context, out *sse, ch <-chan any, each func(any) bool) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case v := <-ch:
			if !each(v) {
				return
			}
		case <-t.C:
			if !out.send("ping", "", struct{}{}) {
				return
			}
		}
	}
}
