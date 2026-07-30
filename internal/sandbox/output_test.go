package sandbox

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLimitedBuffer_UnderLimit(t *testing.T) {
	b := &limitedBuffer{limit: 100}
	n, err := b.Write([]byte("hello"))
	assert.NoError(t, err)
	assert.Equal(t, 5, n)
	assert.Equal(t, "hello", b.String())
	assert.False(t, b.truncated)
}

func TestLimitedBuffer_ExactlyAtLimit(t *testing.T) {
	b := &limitedBuffer{limit: 5}
	_, err := b.Write([]byte("hello"))
	assert.NoError(t, err)
	assert.Equal(t, "hello", b.String())
	assert.False(t, b.truncated)
}

func TestLimitedBuffer_TruncatesOverLimit(t *testing.T) {
	b := &limitedBuffer{limit: 5}
	n, err := b.Write([]byte("hello world"))
	assert.NoError(t, err)
	assert.Equal(t, 11, n) // reports full length even though it discarded some
	assert.Equal(t, "hello", b.String())
	assert.True(t, b.truncated)
}

func TestLimitedBuffer_MultipleWritesAccumulateThenTruncate(t *testing.T) {
	b := &limitedBuffer{limit: 10}
	_, _ = b.Write([]byte("12345"))
	_, _ = b.Write([]byte("67890"))
	assert.Equal(t, "1234567890", b.String())
	assert.False(t, b.truncated)

	_, _ = b.Write([]byte("more"))
	assert.Equal(t, "1234567890", b.String())
	assert.True(t, b.truncated)
}

func TestLimitedBuffer_WriteAfterTruncatedIsNoop(t *testing.T) {
	b := &limitedBuffer{limit: 3}
	_, _ = b.Write([]byte("abcdef"))
	before := b.String()
	_, _ = b.Write([]byte(strings.Repeat("x", 1000)))
	assert.Equal(t, before, b.String())
}
