//go:build !darwin && !windows

package codexacct

import "context"

const restartSupported = false

type unsupportedControl struct{}

func Platform() Control { return unsupportedControl{} }

func (unsupportedControl) Prepare(context.Context) error { return ErrNoRestart }
func (unsupportedControl) Quit(context.Context) error    { return ErrNoRestart }
func (unsupportedControl) Open(context.Context) error    { return ErrNoRestart }
