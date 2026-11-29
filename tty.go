package main

import (
	"io"
	"os"
)

// duplexTTY pairs separate read and write ends of a console. Windows has no
// /dev/tty; CONIN$ and CONOUT$ must be opened independently.
type duplexTTY struct {
	in  *os.File
	out *os.File
}

func (t *duplexTTY) Read(p []byte) (int, error)  { return t.in.Read(p) }
func (t *duplexTTY) Write(p []byte) (int, error) { return t.out.Write(p) }

func (t *duplexTTY) Close() error {
	return closeTTYPair(t.in, t.out)
}

// closeTTYPair closes both ends of a duplex console. The out end is always
// closed, even when closing in fails, so neither handle is leaked.
func closeTTYPair(in, out io.Closer) error {
	errIn := in.Close()
	errOut := out.Close()
	if errIn != nil {
		return errIn
	}
	return errOut
}
