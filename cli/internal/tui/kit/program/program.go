package program

import (
	"os"

	tea "github.com/charmbracelet/bubbletea"
	"golang.org/x/term"
)

// NewTeaProgram creates a Bubble Tea program that disables TTY input when stderr is
// not a terminal. Explicit caller options are appended after the default so callers
// (such as tests supplying a custom reader with tea.WithInput) can override it.
func NewTeaProgram(model tea.Model, opts ...tea.ProgramOption) *tea.Program {
	if !term.IsTerminal(int(os.Stderr.Fd())) {
		opts = append([]tea.ProgramOption{tea.WithInput(nil)}, opts...)
	}

	return tea.NewProgram(model, opts...)
}
