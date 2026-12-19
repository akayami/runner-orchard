//go:build !windows && !darwin

package main

import (
	"encoding/json"
	"errors"
)

func supervise(*json.Decoder) error {
	return errors.New("worker supervision runs on macOS and Windows; Linux runs the collector only")
}

func workerCommand(string, []string) error {
	return errors.New("pause and resume run on macOS and Windows; on Linux stop or start the runner containers")
}

func workerPowerCommand(string, []string) error {
	return errors.New("AC power plan management requires Windows")
}
