package core

import (
	"errors"
	"strings"

	"deploy-core/internal/apierr"
	"deploy-core/internal/store"
)

// where builds the clause of a filtered query, values always passed separately.
type where struct {
	parts []string
	args  []any
}

func (w *where) add(cond string, args ...any) {
	w.parts = append(w.parts, cond)
	w.args = append(w.args, args...)
}

func (w *where) eq(col, v string) {
	if v != "" {
		w.add(col+` = ?`, v)
	}
}

func (w *where) in(col string, vs []string) {
	if len(vs) == 0 {
		return
	}
	a := make([]any, len(vs))
	for i, v := range vs {
		a[i] = v
	}
	w.add(col+` IN (?`+strings.Repeat(",?", len(vs)-1)+`)`, a...)
}

func (w *where) sql() string {
	if len(w.parts) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.parts, " AND ")
}

// cutPage receives one more line than requested: it only tells that more exist.
func cutPage[T any](list []T, limit int, id func(T) string) ([]T, string) {
	if len(list) <= limit {
		return list, ""
	}
	return list[:limit], id(list[limit-1])
}

// nf turns a missing row into a 404.
func nf(err error, what string) error {
	if errors.Is(err, store.ErrNotFound) {
		return apierr.NotFound(what)
	}
	return err
}

func dockerError(err error) error {
	return apierr.New(502, "docker_error", "Docker refused: %s", err)
}

// busyError: another job holds what is needed; jobId lets you follow it.
func busyError(title, jobID string) error {
	return &apierr.Error{Status: 409, Code: "busy", Message: "another operation is in progress: " + title, Details: []apierr.Field{{Field: "jobId", Message: jobID}}}
}

func siteURL(host string, https bool) string {
	if https {
		return "https://" + host
	}
	return "http://" + host
}

// inUse: the item is still used, the services concerned are named.
func inUse[T any](what string, l []T, name func(T) string) error {
	used := []string{}
	for _, x := range l {
		used = append(used, name(x))
	}
	return apierr.Conflict("in_use", "%s used by %s", what, strings.Join(used, ", "))
}

func refName(r ServiceRef) string { return r.Name }
