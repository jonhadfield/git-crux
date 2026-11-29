//go:build windows

package main

import (
	"io"
	"os"
)

// windowsTTY pairs CONIN$ (keyboard) with CONOUT$ (console screen). Windows has
// no /dev/tty; reading and writing go through separate console devices.
type windowsTTY struct {
	in  *os.File
	out *os.File
}

func (t *windowsTTY) Read(p []byte) (int, error)  { return t.in.Read(p) }
func (t *windowsTTY) Write(p []byte) (int, error) { return t.out.Write(p) }
func (t *windowsTTY) Close() error {
	errIn := t.in.Close()
	errOut := t.out.Close()
	if errIn != nil {
		return errIn
	}
	return errOut
}

// openTTY opens the controlling console for reading and writing. Git hooks do
// not connect stdin to the terminal, so prompts and the spinner talk here.
func openTTY() (io.ReadWriteCloser, error) {
	in, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	out, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		_ = in.Close()
		return nil, err
	}
	return &windowsTTY{in: in, out: out}, nil
}
