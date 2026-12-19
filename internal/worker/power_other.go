//go:build !windows && !darwin

package worker

func ACPower() *bool { return nil }
