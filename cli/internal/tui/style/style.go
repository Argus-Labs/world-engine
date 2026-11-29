package style

import "github.com/charmbracelet/lipgloss"

const (
	Yellow     = "178"
	Orange     = "166"
	DarkOrange = "136"
)

//nolint:gochecknoglobals // read-only style definitions initialized once
var (
	Container = lipgloss.NewStyle().Border(lipgloss.NormalBorder()).Padding(1, 2).
			BorderForeground(lipgloss.Color("#ff8c00"))

	QuestionIcon    = lipgloss.NewStyle().Foreground(lipgloss.Color("251")).SetString("? ").Bold(true)
	CrossIcon       = lipgloss.NewStyle().Foreground(lipgloss.Color("9")).SetString("✗ ").Bold(true)
	TickIcon        = lipgloss.NewStyle().Foreground(lipgloss.Color(Yellow)).SetString("✓ ").Bold(true)
	TodoIcon        = lipgloss.NewStyle().SetString("• ").Bold(true)
	DoubleRightIcon = lipgloss.NewStyle().Foreground(lipgloss.Color("251")).SetString("» ").Bold(true)
	ChevronIcon     = lipgloss.NewStyle().Foreground(lipgloss.Color("251")).SetString("› ").Bold(true)
)

func ForegroundPrint(text string, color string) string {
	return lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render(text)
}
