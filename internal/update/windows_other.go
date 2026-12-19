//go:build !windows

package update

import (
	"context"
	"errors"
)

func RunWindows(context.Context, Options, string, string) error {
	return errors.New("Windows updater requires Windows")
}
