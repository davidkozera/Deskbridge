package ffenc

import (
	"os/exec"
	"syscall"
)

// Yield is how far an encoder steps back for other programs (the "nice"
// value of its process): on a Steam Deck the game being played matters
// more than the picture of it being sent, so when both want the processor
// the game gets it first. An encoder on the graphics hardware hardly
// uses the processor and is not held back by this.
const Yield = 5

func yield(cmd *exec.Cmd) {
	if cmd.Process != nil {
		syscall.Setpriority(syscall.PRIO_PROCESS, cmd.Process.Pid, Yield)
	}
}
