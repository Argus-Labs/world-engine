package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/argus-labs/world-engine/cli/internal/tui/style"
)

// setupStep identifies each step in the setup wizard.
type setupStep int

const (
	stepName setupStep = iota
	stepTemplate
	stepClone
	stepTidy
)

type stepStatus int

const (
	stepIncomplete stepStatus = iota
	stepComplete
	stepFailed
)

type stepEntry struct {
	text   string
	status stepStatus
	err    error
}

type stepStartMsg struct{}
type stepCompleteMsg struct{ err error }
type stepStartedMsg struct{ index setupStep }
type stepCompletedMsg struct{ index setupStep }
type stepErrorMsg struct {
	index setupStep
	err   error
}
type allStepsCompletedMsg struct{}

type stepListModel struct {
	index   int
	steps   []stepEntry
	spinner spinner.Model
}

func newSetupSteps() stepListModel {
	s := spinner.New()
	s.Spinner = spinner.Dot
	s.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("#ff8c00"))

	return stepListModel{
		steps: []stepEntry{
			{text: "Set game shard name"},
			{text: "Choose a starting template for your game"},
			{text: "Initialize game shard with selected template"},
			{text: "Tidy template go.mod dependencies"},
		},
		spinner: s,
	}
}

func (m stepListModel) startCmd() tea.Cmd {
	return func() tea.Msg { return stepStartMsg{} }
}

func (m stepListModel) completeStepCmd(err error) tea.Cmd {
	return func() tea.Msg { return stepCompleteMsg{err: err} }
}

func (m stepListModel) Update(msg tea.Msg) (stepListModel, tea.Cmd) {
	switch msg := msg.(type) {
	case stepStartMsg:
		return m, m.spinner.Tick
	case stepCompleteMsg:
		if msg.err != nil {
			m.steps[m.index].status = stepFailed
			m.steps[m.index].err = msg.err
			idx := setupStep(m.index)

			return m, func() tea.Msg { return stepErrorMsg{index: idx, err: msg.err} }
		}

		m.steps[m.index].status = stepComplete
		doneIdx := setupStep(m.index)

		if m.index == len(m.steps)-1 {
			return m, tea.Sequence(
				func() tea.Msg { return stepCompletedMsg{index: doneIdx} },
				func() tea.Msg { return allStepsCompletedMsg{} },
			)
		}

		m.index++
		nextIdx := setupStep(m.index)

		return m, tea.Sequence(
			func() tea.Msg { return stepCompletedMsg{index: doneIdx} },
			func() tea.Msg { return stepStartedMsg{index: nextIdx} },
		)
	default:
		var cmd tea.Cmd

		m.spinner, cmd = m.spinner.Update(msg)

		return m, cmd
	}
}

func (m stepListModel) View() string {
	var b strings.Builder

	for i, step := range m.steps {
		var icon string

		switch step.status {
		case stepIncomplete:
			if i == m.index {
				icon = m.spinner.View()
			} else {
				icon = style.TodoIcon.Render()
			}
		case stepComplete:
			icon = style.TickIcon.Render()
		case stepFailed:
			icon = style.CrossIcon.Render()
		}

		fmt.Fprint(&b, icon, step.text)

		if i != len(m.steps)-1 {
			b.WriteByte('\n')
		}
	}

	return style.Container.Render(b.String())
}
