//go:build windows

package main

import (
	"io"
	"os"
)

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
	return &duplexTTY{in: in, out: out}, nil
}
