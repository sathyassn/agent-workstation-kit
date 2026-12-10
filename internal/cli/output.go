package cli

import (
	"io"
	"os"
)

// outputFlags are the two flags that choose the output mode.
type outputFlags struct {
	json  bool
	plain bool
}

// isTerminal reports whether w is an *os.File attached to a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isTerminalFd(f.Fd())
}
