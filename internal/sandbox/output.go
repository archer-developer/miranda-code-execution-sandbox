package sandbox

import "bytes"

// limitedBuffer is an io.Writer that caps how much data it retains, tracking
// whether anything was discarded. Standard library has io.LimitReader for
// reads but no writer equivalent, and we need one here so a runaway print
// loop in untrusted code can't grow a captured-output string without bound.
// Write always reports success (even once truncated) so callers piping a
// container's stdout/stderr into it never see a write error mid-stream.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.truncated {
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}
