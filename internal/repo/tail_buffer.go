package repo

import "bytes"

// tailBuffer is an io.Writer that keeps only the last limit bytes written to
// it, so a child process cannot grow the parent's memory with its output.
type tailBuffer struct {
	buf     []byte
	limit   int
	dropped bool
	last    byte
}

func newTailBuffer(limit int) *tailBuffer {
	return &tailBuffer{limit: limit}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= t.limit {
		cut := len(p) - t.limit
		switch {
		case cut > 0:
			t.last, t.dropped = p[cut-1], true
		case len(t.buf) > 0:
			t.last, t.dropped = t.buf[len(t.buf)-1], true
		}
		t.buf = append(t.buf[:0], p[cut:]...)
		return n, nil
	}
	// Compacting only once the buffer reaches twice the limit keeps a child
	// that writes many short lines from costing a full copy per line.
	if len(t.buf)+len(p) > 2*t.limit {
		cut := len(t.buf) + len(p) - t.limit
		t.last, t.dropped = t.buf[cut-1], true
		t.buf = append(t.buf[:0], t.buf[cut:]...)
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// Bytes returns at most limit bytes of the output's tail. When the cut fell
// inside a line, that partial line is left out so it is never read as a whole
// line (or a stdout marker).
func (t *tailBuffer) Bytes() []byte {
	b, last, dropped := t.buf, t.last, t.dropped
	if cut := len(b) - t.limit; cut > 0 {
		b, last, dropped = b[cut:], b[cut-1], true
	}
	if dropped && last != '\n' {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return b
}
