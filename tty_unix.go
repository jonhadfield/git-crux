//go:build !windows

package main

import (
	"io"
	"os"
)

// openTTY opens the controlling terminal for reading and writing. Git hooks do
// not connect stdin to the terminal, so prompts and the spinner talk here.
func openTTY() (io.ReadWriteCloser, error) {
	return os.OpenFile("/dev/tty", os.O_RDWR, 0)
}
