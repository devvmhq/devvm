package capped

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// A Writer passes on the first bytes, up to its cap, across writes, and
// takes the rest as written; its writer's failure is the write's.
func TestWriter(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out, 5)
	for _, s := range []string{"abc", "def", "ghi"} {
		if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
			t.Errorf("write %q: %d, %v", s, n, err)
		}
	}
	if out.String() != "abcde" {
		t.Errorf("wrote %q", out.String())
	}
	broken := errors.New("broken")
	if _, err := NewWriter(failing{broken}, 5).Write([]byte("x")); !errors.Is(err, broken) {
		t.Errorf("a failing writer: %v", err)
	}
	// Past the cap, nothing reaches the writer, so nothing fails.
	if n, err := NewWriter(failing{broken}, 0).Write([]byte("x")); n != 1 || err != nil {
		t.Errorf("past the cap: %d, %v", n, err)
	}
}

// failing is a writer that fails with its error.
type failing struct{ err error }

func (f failing) Write([]byte) (int, error) { return 0, f.err }

// A Buffer keeps the first bytes, up to its cap; io.Copy, as os/exec
// copies a command's output, goes through its Write.
func TestBuffer(t *testing.T) {
	b := NewBuffer(4)
	if n, err := b.Write([]byte("abcdef")); n != 6 || err != nil || b.String() != "abcd" || string(b.Bytes()) != "abcd" {
		t.Errorf("buffer: %d, %v, %q", n, err, b.String())
	}
	b = NewBuffer(4)
	if _, err := io.Copy(b, strings.NewReader(strings.Repeat("x", 1<<20))); err != nil || b.String() != "xxxx" {
		t.Errorf("copied: %q, %v", b.String(), err)
	}
	if _, ok := any(b).(io.ReaderFrom); ok {
		t.Error("a Buffer has a ReadFrom")
	}
}
