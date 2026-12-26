//go:build !darwin && !windows

package agacct

import "context"

func canRestart() bool { return false }

type unsupportedControl struct{}

func Platform() Control { return unsupportedControl{} }

func (unsupportedControl) Running(context.Context) (bool, error) { return false, nil }
func (unsupportedControl) Prepare(context.Context) error         { return ErrNoRestart }
func (unsupportedControl) Quit(context.Context) error            { return ErrNoRestart }
func (unsupportedControl) Open(context.Context) error            { return ErrNoRestart }
