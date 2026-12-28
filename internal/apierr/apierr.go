// Package apierr: domain errors with a stable code, returned as is by the API.
package apierr

import "fmt"

// Field = an entry of `error.details` (offending field, YAML line if any).
type Field struct {
	Field   string `json:"field"`
	Message string `json:"message"`
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
}

type Error struct {
	Status  int     `json:"status"`
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Details []Field `json:"details"`
}

func (e *Error) Error() string { return e.Message }

func New(status int, code, format string, a ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, a...)}
}

func Invalid(details ...Field) *Error {
	msg := "invalid request"
	if len(details) > 0 {
		msg = details[0].Message
	}
	return &Error{Status: 400, Code: "validation_error", Message: msg, Details: details}
}

func BadField(field, format string, a ...any) *Error {
	return Invalid(Field{Field: field, Message: fmt.Sprintf(format, a...)})
}

func NotFound(what string) *Error { return New(404, "not_found", "%s not found", what) }

func Conflict(code, format string, a ...any) *Error { return New(409, code, format, a...) }

func Unavailable(code, format string, a ...any) *Error { return New(503, code, format, a...) }
