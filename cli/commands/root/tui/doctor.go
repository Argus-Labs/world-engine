package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/argus-labs/world-engine/cli/internal/dependency"
	"github.com/argus-labs/world-engine/cli/internal/tui/style"
)

type doctorCheckResultMsg struct {
	statuses []dependency.Status
}

type WorldDoctorModel struct {
	statuses []dependency.Status
}

func NewWorldDoctorModel() WorldDoctorModel {
	return WorldDoctorModel{}
}

// Init checks the required CLI dependencies asynchronously.
func (m WorldDoctorModel) Init() tea.Cmd {
	return func() tea.Msg {
		statuses, _ := dependency.CheckAll(
			dependency.Git,
			dependency.Go,
			dependency.Docker,
			dependency.DockerDaemon,
		)

		return doctorCheckResultMsg{statuses: statuses}
	}
}

func (m WorldDoctorModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlC {
			return m, tea.Quit
		}
	case doctorCheckResultMsg:
		m.statuses = msg.statuses
		return m, tea.Quit
	}

	return m, nil
}

func (m WorldDoctorModel) View() string {
	var listBuilder, helpBuilder strings.Builder

	for _, s := range m.statuses {
		if s.Installed {
			listBuilder.WriteString(style.TickIcon.Render() + " " + s.Name + "\n")
		} else {
			listBuilder.WriteString(style.CrossIcon.Render() + " " + s.Name + "\n")
			helpBuilder.WriteString(s.Help + "\n")
		}
	}

	out := style.Container.Render("--- World CLI Doctor ---") + "\n\n"
	out += "Checking dependencies...\n"
	out += listBuilder.String() + "\n" + helpBuilder.String() + "\n"

	return out
}
