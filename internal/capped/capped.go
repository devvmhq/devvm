// Package capped holds what a program writes to a cap, so a VM or a
// server can't make devvm keep, or log, more of it than that: a Writer
// passes the first bytes on to another writer, and a Buffer keeps them.
// It imports only the standard library.
package capped

import (
	"bytes"
	"io"
	"sync"
)

// Writer writes to its writer the first bytes written to it, up to its
// cap, and takes the rest without writing them, so a command whose output
// it is doesn't fail. A command's standard output and error may write to
// one at once. It has no ReadFrom, which io.Copy (os/exec's copy of a
// command's output) would read through without end.
type Writer struct {
	mu   sync.Mutex
	w    io.Writer
	left int
}

// NewWriter writes the first limit bytes written to it to w.
func NewWriter(w io.Writer, limit int) *Writer { return &Writer{w: w, left: limit} }

func (c *Writer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := min(len(p), c.left); n > 0 {
		c.left -= n
		if _, err := c.w.Write(p[:n]); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// Buffer keeps the first bytes written to it, up to its cap, and takes the
// rest without keeping them (Writer).
type Buffer struct {
	buf bytes.Buffer
	w   Writer
}

// NewBuffer keeps the first limit bytes written to it.
func NewBuffer(limit int) *Buffer {
	b := &Buffer{}
	b.w = Writer{w: &b.buf, left: limit}
	return b
}

func (b *Buffer) Write(p []byte) (int, error) { return b.w.Write(p) }

// Bytes and String are what it kept.
func (b *Buffer) Bytes() []byte {
	b.w.mu.Lock()
	defer b.w.mu.Unlock()
	return b.buf.Bytes()
}

func (b *Buffer) String() string { return string(b.Bytes()) }
