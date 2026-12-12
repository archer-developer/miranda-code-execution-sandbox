package sessions

import "bytes"

// limitedBuffer is a local copy of sandbox.limitedBuffer — an io.Writer that
// caps how much data it retains and records whether any data was truncated.
// Standard library has io.LimitReader for reads but no writer equivalent.
// Write always reports success (even once truncated) so callers piping a
// container's stdout/stderr into it never see a write error mid-stream.
//
// The same type exists in the sandbox package; it is duplicated here rather
// than exported from sandbox to avoid cross-package coupling between two
// sibling packages that otherwise have no shared concerns.
type limitedBuffer struct {
	buf       bytes.Buffer
	Limit     int
	Truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Truncated {
		return len(p), nil
	}
	remaining := b.Limit - b.buf.Len()
	if remaining <= 0 {
		b.Truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf.Write(p[:remaining])
		b.Truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}
