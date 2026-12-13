package debugger

type Cmd struct {
	Inspect *InspectCmd `cmd:"" help:"Read a World shard’s systems and wire schema"`
	State   *StateCmd   `cmd:"" help:"Read a World shard’s current tick and state"`
	Send    *SendCmd    `cmd:"" help:"Send one JSON command as a dev player"`
	Pause   *PauseCmd   `cmd:"" help:"Pause ticking"`
	Resume  *ResumeCmd  `cmd:"" help:"Resume ticking"`
	Step    *StepCmd    `cmd:"" help:"Advance ticks and stay paused"`
	Reset   *ResetCmd   `cmd:"" help:"Reset the simulation to its initial state"`
}
