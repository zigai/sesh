package clibase

import (
	"io"
	"os"

	"github.com/charmbracelet/x/term"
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

// IsTerminalInput reports whether reader is backed by an interactive terminal.
func IsTerminalInput(reader io.Reader) bool {
	file, ok := reader.(*os.File)
	if !ok {
		return false
	}

	return term.IsTerminal(file.Fd())
}
