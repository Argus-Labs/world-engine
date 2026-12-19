package world

type admittedCmd struct {
	sender   Identity
	body     any
	replyIdx int
}

// OnCommand registers a global command intake gate that runs before [Game.Update] for every
// admitted player command in arrival order. Returning a non-empty string rejects the command with
// [ReplyRejected] and that message; returning "" allows the command to proceed to subsequent gates
// and [Command.All].
//
// Commands rejected by an OnCommand gate are skipped by [Command.All] so handlers never observe
// unauthorized or invalid commands, and retain [ReplyRejected] even if Update never iterates that
// command's queue. Host inputs ([Input]) and malformed or unknown commands ([ReplyBadRequest])
// bypass OnCommand gates.
func (r *Registry) OnCommand(fn func(ctx *Context, sender Identity, cmd any) string) {
	if fn != nil {
		r.w.onCommand = append(r.w.onCommand, fn)
	}
}

func (w *World) runCommandGates(ctx *Context) {
	for i := range w.admittedCmds {
		entry := &w.admittedCmds[i]
		rep := &w.replies[entry.replyIdx]

		for _, fn := range w.onCommand {
			if reason := fn(ctx, entry.sender, entry.body); reason != "" {
				if rep.Code == ReplyOK {
					rep.Code = ReplyRejected
					rep.Message = reason
				}

				break
			}
		}
	}
}
