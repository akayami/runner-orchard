//go:build !darwin

package main

import "errors"

func gateCommand([]string) error { return errors.New("the runner gate is macOS-only") }
