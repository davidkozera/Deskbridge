//go:build !linux

// Package selfupdate lets the relay bring itself up to date. The relay
// runs on Linux; elsewhere there is nothing to do.
package selfupdate

import (
	"context"
	"errors"
)

const CheckArg = "selfcheck"

var ErrBusy = errors.New("an update is already under way")

type Updater struct {
	Current string
	Before  func()
	Log     func(format string, args ...any)
}

func (u *Updater) State() string                    { return "" }
func (u *Updater) Newest(context.Context) error     { return errors.New("only on Linux") }
func (u *Updater) To(context.Context, string) error { return errors.New("only on Linux") }
