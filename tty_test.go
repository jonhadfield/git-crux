package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

type errCloser struct{ err error }

func (e errCloser) Close() error { return e.err }

type countCloser struct {
	n   *int
	err error
}

func (c countCloser) Close() error {
	*c.n++
	return c.err
}

func TestCloseTTYPair(t *testing.T) {
	t.Run("both succeed", func(t *testing.T) {
		if err := closeTTYPair(errCloser{}, errCloser{}); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
	})
	t.Run("prefers in error", func(t *testing.T) {
		inErr := errors.New("in")
		outErr := errors.New("out")
		err := closeTTYPair(errCloser{inErr}, errCloser{outErr})
		if !errors.Is(err, inErr) {
			t.Fatalf("got %v, want in error", err)
		}
	})
	t.Run("returns out error when in succeeds", func(t *testing.T) {
		outErr := errors.New("out")
		err := closeTTYPair(errCloser{}, errCloser{outErr})
		if !errors.Is(err, outErr) {
			t.Fatalf("got %v, want out error", err)
		}
	})
	t.Run("always closes out", func(t *testing.T) {
		var outClosed int
		inErr := errors.New("in")
		_ = closeTTYPair(errCloser{inErr}, countCloser{n: &outClosed, err: nil})
		if outClosed != 1 {
			t.Fatalf("out Closed %d times, want 1", outClosed)
		}
	})
}

func TestDuplexTTYReadWriteClose(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in")
	outPath := filepath.Join(dir, "out")
	if err := os.WriteFile(inPath, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(inPath)
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	tty := &duplexTTY{in: in, out: out}

	buf := make([]byte, 5)
	n, err := tty.Read(buf)
	if err != nil || n != 5 || string(buf) != "hello" {
		t.Fatalf("Read = %q, %d, %v", buf[:n], n, err)
	}
	if _, err := tty.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	if err := tty.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "world" {
		t.Fatalf("out file = %q, want %q", got, "world")
	}
}

func TestOpenTTY(t *testing.T) {
	tty, err := openTTY()
	if err != nil {
		t.Skip("no controlling terminal:", err)
	}
	defer tty.Close()

	if _, err := io.WriteString(tty, ""); err != nil {
		t.Fatalf("Write: %v", err)
	}
}
