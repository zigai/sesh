package clibase

import (
	"io"
	"os"
)

// TerminalFile finds the file behind a command's staged output writer.
func TerminalFile(writer io.Writer) (*os.File, bool) {
	if file, ok := writer.(*os.File); ok {
		return file, true
	}

	if wrapper, ok := writer.(interface{ Unwrap() io.Writer }); ok {
		return TerminalFile(wrapper.Unwrap())
	}

	return nil, false
}
