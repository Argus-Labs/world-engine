//nolint:forbidigo // Printer is used for customer friendly output to terminal
package printer

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/guumaster/logsymbols"
)

//nolint:gochecknoglobals // read only, initialize objects once for performance.
var (
	boldStyle         = lipgloss.NewStyle().Bold(true)
	notificationStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("178")) // Bright yellow, good for notifications
)

func Successf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	printNewlineSafeStyledMessage(string(logsymbols.Success)+" "+msg, boldStyle)
}

// Errorln prints msg as one ✖ entry, later lines indented under it. Styled
// line by line: lipgloss pads a multi-line render to its widest line.
func Errorln(msg string) {
	prefix := string(logsymbols.Error) + " "
	for line := range strings.SplitSeq(msg, "\n") {
		fmt.Println(boldStyle.Render(prefix + line))
		prefix = "  "
	}
}

// Errorf is Errorln with a format; a trailing newline in it is optional.
func Errorf(format string, args ...any) {
	Errorln(strings.TrimSuffix(fmt.Sprintf(format, args...), "\n"))
}

func Infoln(msg string) {
	fmt.Println(msg)
}

func Infof(format string, args ...any) {
	fmt.Printf(format, args...)
}

func Notificationf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	printNewlineSafeStyledMessage(msg, notificationStyle)
}

func Notificationln(msg string) {
	fmt.Println(notificationStyle.Render(msg))
}

func NewLine(numberOfLines int) {
	if numberOfLines <= 0 {
		return
	}

	fmt.Print(strings.Repeat("\n", numberOfLines))
}

func printNewlineSafeStyledMessage(msg string, style lipgloss.Style) {
	if before, ok := strings.CutSuffix(msg, "\n"); ok {
		fmt.Println(style.Render(before))
	} else {
		fmt.Print(style.Render(msg))
	}
}
