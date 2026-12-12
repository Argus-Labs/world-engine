package tui

import (
	"path/filepath"

	"github.com/charmbracelet/bubbles/list"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/tui/style"
	"github.com/argus-labs/world-engine/cli/pkg/dnslabel"
	"github.com/argus-labs/world-engine/cli/pkg/worldscaffold"
)

// projectNameErrMsg is shown when a project name isn't dnslabel-canonical (the
// form the shard chart's ingress path expects). Shared by the interactive
// input and the directory-argument path. The 63-character limit matches the
// DNS-1123 label constraint enforced by dnslabel.IsCanonical.
const projectNameErrMsg = "Name must use lowercase letters, numbers, and single hyphens (max 63 characters, e.g. my-game)"

// CloneFinishedMsg signals that the async clone operation has completed.
type CloneFinishedMsg struct {
	Err error
	// Origin says where the template came from, when Err is nil.
	Origin worldscaffold.Origin
}

// TidyFinishedMsg signals that the async tidy operation has completed.
type TidyFinishedMsg struct {
	Err     error
	Removed bool
	// Engine is the World Engine the tidied project requires, when Err is nil.
	Engine worldscaffold.Requirement
}

// NewLogMsg signals a new log line to display.
type NewLogMsg struct {
	Log string
}

// NewLogCmd returns a command that emits a log message.
func NewLogCmd(log string) tea.Cmd {
	return func() tea.Msg {
		return NewLogMsg{Log: log}
	}
}

// templateItem implements list.Item for BubbleTea list component.
type templateItem struct {
	template worldscaffold.GameTemplate
}

func (i templateItem) Title() string       { return i.template.Name }
func (i templateItem) Description() string { return i.template.Description }
func (i templateItem) FilterValue() string { return i.template.Name }

// WorldSetupModel is the Bubble Tea model for the setup wizard.
type WorldSetupModel struct {
	logs             []string
	steps            stepListModel
	projectNameInput textinput.Model
	// targetDir stores the full destination path. projectNameInput stores only the project name.
	// An empty targetDir selects the interactive input.
	targetDir        string
	templateList     list.Model
	selectedTemplate *worldscaffold.GameTemplate
	templateFlag     string // Template name from --template flag (validated when step starts)
	templateDir      string // Local template root from --template-dir; empty clones the template
	showTemplateList bool
	templateErr      error
	nameErr          string // Inline validation error for the project name input
}

// NewWorldSetupModel creates a new setup model.
func NewWorldSetupModel(directory, templateFlag string) WorldSetupModel {
	pnInput := textinput.New()
	pnInput.Prompt = style.DoubleRightIcon.Render()
	pnInput.Placeholder = "starter-game"
	pnInput.Width = 50

	setupSteps := newSetupSteps()

	templates := worldscaffold.GetAvailableTemplates()

	templateItems := make([]list.Item, len(templates))
	for i, template := range templates {
		templateItems[i] = templateItem{template: template}
	}

	delegate := list.NewDefaultDelegate()
	delegate.Styles.SelectedTitle = delegate.Styles.SelectedTitle.Foreground(lipgloss.Color("#ff8c00")).
		Border(lipgloss.NormalBorder(), false, false, false, true).BorderForeground(lipgloss.Color("#ff8c00"))
	delegate.Styles.SelectedDesc = delegate.Styles.SelectedDesc.Foreground(lipgloss.Color("#c45c00")).
		Border(lipgloss.NormalBorder(), false, false, false, true).BorderForeground(lipgloss.Color("#ff8c00"))

	templateList := list.New(templateItems, delegate, 100, 30)
	templateList.SetShowHelp(true)
	templateList.SetShowStatusBar(false)
	templateList.SetFilteringEnabled(true)
	templateList.SetShowTitle(false)

	var templateErr error
	if len(templateItems) == 0 {
		templateErr = eris.New("no templates available - this is a configuration error")
	}

	nameErr := ""
	targetDir := ""

	if directory != "" {
		targetDir = directory
		dirName := filepath.Base(directory)
		pnInput.SetValue(dirName)

		if !dnslabel.IsCanonical(dirName) {
			nameErr = projectNameErrMsg
		}
	}
	// Only ask for a name when no valid one was passed; Init skips the name step otherwise.
	if targetDir == "" || nameErr != "" {
		pnInput.Focus()
	}

	return WorldSetupModel{
		steps:            setupSteps,
		projectNameInput: pnInput,
		targetDir:        targetDir,
		templateList:     templateList,
		templateFlag:     templateFlag,
		templateErr:      templateErr,
		nameErr:          nameErr,
	}
}

// WithTemplateDir makes the model take the template from a local template root, a World Engine
// checkout or its pkg/template directory, instead of cloning it (see worldscaffold.Source).
func (m WorldSetupModel) WithTemplateDir(dir string) WorldSetupModel {
	m.templateDir = dir

	return m
}

// Init returns an initial command for the application to run.
func (m WorldSetupModel) Init() tea.Cmd {
	if m.templateErr != nil {
		return tea.Quit
	}
	// If a valid project name was passed as an argument, skip the 1st step. An
	// invalid arg name falls through to the input so the user can fix it (the
	// error is already set on the model).
	if name := m.projectNameInput.Value(); name != "" && dnslabel.IsCanonical(name) {
		return tea.Sequence(textinput.Blink, m.steps.startCmd(), m.steps.completeStepCmd(nil))
	}

	return tea.Sequence(textinput.Blink, m.steps.startCmd())
}
