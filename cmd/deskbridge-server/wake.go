//go:build windows

package main

// Waking over the network (see internal/wake).
//
// This PC tells each client the hardware addresses of its network
// adapters, to be woken by later. It sends wake-ups for other PCs when a
// client asks, since a client away from home cannot broadcast on this
// network itself. And it sees to it that its own adapters are set to wake
// the PC, because on many, Wi-Fi ones above all, Windows has that off.

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/wake"
)

// wakeFor broadcasts wake-ups on this PC's networks for a client.
func wakeFor(s *session, p []byte) {
	macs := wake.Decode(p)
	if macs == nil {
		return
	}
	go func() {
		if _, err := wake.Send(macs); err != nil {
			log.Printf("%s: a wake-up could not be sent: %v", s.remote, err)
			s.c.Send(proto.MsgNotice, true, append([]byte{proto.NoticeGeneral}, "The remote PC could not send the wake-up: "+err.Error()+"."...))
			return
		}
		log.Printf("%s: sent a wake-up for %s", s.remote, wake.Format(macs))
	}()
}

// armWake turns on "wake on magic packet" for this PC's network adapters
// that have it turned off. Adapters that already have it on, or that
// cannot do it, are left alone, so this changes something at most once
// for each adapter (changing it makes the adapter drop off the network
// for a moment). A file called nowake.txt beside the server stops it.
func armWake() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "nowake.txt")); err == nil {
		return
	}
	const script = `$ErrorActionPreference = 'SilentlyContinue'
Get-NetAdapter -Physical | ForEach-Object {
  $p = Get-NetAdapterPowerManagement -Name $_.Name
  if ($p -and "$($p.WakeOnMagicPacket)" -eq 'Disabled') {
    try {
      Set-NetAdapterPowerManagement -Name $_.Name -WakeOnMagicPacket Enabled -ErrorAction Stop
      "turned on for " + $_.Name
    } catch {
      "could not be turned on for " + $_.Name + ": " + $_.Exception.Message
    }
  }
}`
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		log.Printf("waking over the network: the adapters' settings could not be checked: %v", err)
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			log.Printf("waking over the network: %s", line)
		}
	}
}
