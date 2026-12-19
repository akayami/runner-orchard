package worker

import (
	"context"
	"fmt"
	"net"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const controlPipe = `\\.\pipe\RunnerOrchardSupervisor`

// The right to append to a file is also the right to create a new instance
// of a named pipe. Grant local desktop clients read/write data without it.
const pipeClientAccess = windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE&^windows.FILE_APPEND_DATA

func newLocalControls(pause PauseFile) (*localControls, net.Listener, error) {
	return listenLocalControls(controlPipe, pause)
}

func listenLocalControls(path string, pause PauseFile) (*localControls, net.Listener, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, nil, err
	}
	descriptor := fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;%s)(A;;0x%x;;;IU)", user.User.Sid, pipeClientAccess)
	listener, err := winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: descriptor})
	if err != nil {
		return nil, nil, err
	}
	return newControls(pause), listener, nil
}

func LocalCommand(ctx context.Context, request LocalRequest) (Status, error) {
	return localCommandAt(ctx, controlPipe, request)
}

func localCommandAt(ctx context.Context, path string, request LocalRequest) (Status, error) {
	conn, err := winio.DialPipeAccess(ctx, path, pipeClientAccess)
	if err != nil {
		return Status{}, fmt.Errorf("Windows supervisor is unavailable: %w", err)
	}
	defer conn.Close()
	deadline, ok := ctx.Deadline()
	return exchange(conn, deadline, ok, request)
}
