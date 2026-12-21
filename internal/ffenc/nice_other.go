//go:build !linux

package ffenc

import "os/exec"

func yield(*exec.Cmd) {}
