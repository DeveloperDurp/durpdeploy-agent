package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const hostSupervisorArgument = "--durpdeploy-host-supervisor"
const hostSupervisorStopped = "durpdeploy-host-stopped/1\n"
const hostCleanupTimeout = 30 * time.Second

// ErrHostProcessCleanup requires a service restart before staging recovery.
var ErrHostProcessCleanup = errors.New("host process cleanup unconfirmed")

// EnableHostSupervisor supervises all host attempts in binaries that call
// HostSupervisorMain before their normal entry point.
func (e *Executor) EnableHostSupervisor() error {
	return e.EnableHostSupervisorIn(nil)
}

// EnableHostSupervisorIn uses a dedicated, empty directory for the claim.
// The caller keeps the directory open for recovery. The executor removes its
// contents after confirmed shutdown. A nil directory selects private temporary storage.
func (e *Executor) EnableHostSupervisorIn(directory *os.File) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate host supervisor: %w", err)
	}
	e.hostSupervisor = executable
	e.hostScripts = directory
	return nil
}

func (e *Executor) scriptDirectory(id int64) (string, func(bool) error, error) {
	var path string
	if e.hostScripts != nil {
		path = e.hostScripts.Name()
	} else {
		path = os.TempDir()
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	if e.hostScripts == nil {
		path, err = os.MkdirTemp(path, fmt.Sprintf("durpdeploy-%d-*", id))
		if err != nil {
			return "", nil, err
		}
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		if e.hostScripts == nil {
			err = errors.Join(err, os.Remove(path))
		}
		return "", nil, err
	}
	if e.hostScripts != nil {
		want, statErr := e.hostScripts.Stat()
		got, rootErr := root.Stat(".")
		entries, readErr := fs.ReadDir(root.FS(), ".")
		if statErr != nil || rootErr != nil || readErr != nil || !os.SameFile(want, got) || len(entries) != 0 {
			return "", nil, errors.Join(ErrHostProcessCleanup, ErrContainerCleanup, statErr, rootErr, readErr, root.Close())
		}
	}
	// A deployment can move its working directory. Purge through the open
	// handle, never through a replacement at its former path.
	return path, func(confirmed bool) error {
		if !confirmed && e.hostScripts != nil {
			// The service must stop surviving descendants before recovery.
			return root.Close()
		}
		entries, err := fs.ReadDir(root.FS(), ".")
		for _, entry := range entries {
			err = errors.Join(err, root.RemoveAll(entry.Name()))
		}
		if e.hostScripts == nil {
			err = errors.Join(err, os.Remove(path))
		}
		return errors.Join(err, root.Close())
	}, nil
}

type hostCommand struct {
	command *exec.Cmd
	report  *os.File
	ack     *os.File
	stop    *os.File
	control *os.File
}

func (e *Executor) supervisedCommand(
	ctx context.Context,
	original *exec.Cmd,
) (*hostCommand, error) {
	if e.hostSupervisor == "" {
		return nil, fmt.Errorf(
			"enable a host supervisor for staged execution: %w",
			ErrInvalidStepExecution,
		)
	}
	report, ack, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create supervisor report pipe: %w", err)
	}
	stop, control, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, report.Close(), ack.Close())
	}
	command := exec.CommandContext(ctx, e.hostSupervisor,
		hostSupervisorArgument, original.Args[0], original.Args[1])
	command.Dir, command.Env = original.Dir, original.Env
	command.ExtraFiles = []*os.File{ack, stop}
	command.WaitDelay = hostCleanupTimeout + 5*time.Second
	command.Cancel = func() error {
		if err := control.Close(); errors.Is(err, os.ErrClosed) {
			return os.ErrProcessDone
		} else {
			return err
		}
	}
	setPgid(command)
	return &hostCommand{command, report, ack, stop, control}, nil
}

func (s *hostCommand) confirm() error {
	if err := s.ack.Close(); err != nil {
		return errors.Join(ErrHostProcessCleanup, ErrContainerCleanup, err)
	}
	data, err := io.ReadAll(io.LimitReader(s.report, 64))
	if err != nil || string(data) != hostSupervisorStopped {
		return errors.Join(ErrHostProcessCleanup, ErrContainerCleanup, err)
	}
	return nil
}

func (s *hostCommand) close() error {
	var result error
	for _, file := range []*os.File{s.report, s.ack, s.stop, s.control} {
		if err := file.Close(); !errors.Is(err, os.ErrClosed) {
			result = errors.Join(result, err)
		}
	}
	return result
}
