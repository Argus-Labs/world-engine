package debugger

type Cmd struct {
	Inspect *InspectCmd `cmd:"" help:"List types and systems, or inspect a type"`
	State   *StateCmd   `cmd:"" help:"Read the current tick and game state"`
	Send    *SendCmd    `cmd:"" help:"Send a command as a dev player"`
	Pause   *PauseCmd   `cmd:"" help:"Pause ticking"`
	Resume  *ResumeCmd  `cmd:"" help:"Resume ticking"`
	Step    *StepCmd    `cmd:"" help:"Advance one or more ticks and stay paused"`
	Reset   *ResetCmd   `cmd:"" help:"Reset to tick zero (requires the debug module)"`
}
