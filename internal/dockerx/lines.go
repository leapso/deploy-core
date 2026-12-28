package dockerx

import (
	"bytes"
	"strings"
)

// maxLine: beyond it, a line is cut instead of filling the memory.
const maxLine = 1 << 20

// LineWriter splits a stream into lines, without their line ending.
type LineWriter struct {
	emit func(string)
	buf  []byte
}

func NewLineWriter(emit func(string)) *LineWriter { return &LineWriter{emit: emit} }

func (w *LineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.emit(strings.TrimSuffix(string(w.buf[:i]), "\r"))
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > maxLine {
		w.Flush()
	}
	return len(p), nil
}

// Flush emits the last line, if the stream does not end with a line break.
func (w *LineWriter) Flush() {
	if len(w.buf) > 0 {
		w.emit(string(w.buf))
		w.buf = nil
	}
}
