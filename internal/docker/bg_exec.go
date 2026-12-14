package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	moby "github.com/moby/moby/client"
	"golang.org/x/term"
)

// ExecOptions describes an independent command in a background container.
type ExecOptions struct {
	Argv        []string
	Interactive bool
	TTY         bool
	Detach      bool
	Env         []string
	Workdir     string
	Stderr      io.Writer // non-TTY stderr; nil uses os.Stderr
}

// CheckTTY verifies that both sides of an interactive attachment are terminals.
func (d *Docker) CheckTTY() error {
	if !d.isTTYFn() {
		return ErrNoTTY
	}

	return nil
}

// AttachBG connects to the named zmx terminal in an already-running container.
// Zmx may initialize the named terminal if it is missing.
func (d *Docker) AttachBG(ctx context.Context, target string) error {
	c, err := d.lookupBGTerminal(ctx, target)
	if err != nil {
		return err
	}

	return d.attachBGContainer(ctx, c, target)
}

// AttachResolvedBG connects to the zmx terminal without resolving the original target again.
func (d *Docker) AttachResolvedBG(ctx context.Context, c BGContainer) error {
	if err := d.CheckTTY(); err != nil {
		return err
	}

	c, err := d.recheckBG(ctx, c)
	if err != nil {
		return err
	}

	return d.attachBGContainer(ctx, c, c.UUID)
}

// ExecBG runs an explicit command independently of the shared zmx terminal.
func (d *Docker) ExecBG(ctx context.Context, target string, opts ExecOptions) error {
	if len(opts.Argv) == 0 {
		return errors.New("command is required")
	}

	if opts.TTY && !opts.Detach {
		if err := d.CheckTTY(); err != nil {
			return err
		}
	}

	c, err := d.lookupBG(ctx, target)
	if err != nil {
		return err
	}

	if err := checkBGTerminalState(c, target); err != nil {
		return err
	}

	return d.runBGExec(ctx, c, opts)
}

func (d *Docker) lookupBGTerminal(ctx context.Context, target string) (BGContainer, error) {
	if err := d.CheckTTY(); err != nil {
		return BGContainer{}, err
	}

	return d.lookupBG(ctx, target)
}

func (d *Docker) attachBGContainer(ctx context.Context, c BGContainer, target string) error {
	if err := checkBGTerminalState(c, target); err != nil {
		return err
	}

	if c.Shell == "" {
		return fmt.Errorf("background container %s has no configured shell metadata", target)
	}

	return d.runBGExec(ctx, c, ExecOptions{
		Argv:        []string{"zmx", "attach", bgSession, c.Shell},
		Interactive: true,
		TTY:         true,
		Env:         bgZMXEnv,
	})
}

func checkBGTerminalState(c BGContainer, target string) error {
	if c.stopped {
		return fmt.Errorf("session stopped; use 'makeslop bg start %s'", target)
	}

	if !c.running {
		return bgStateError(c)
	}

	return nil
}

func (d *Docker) runBGExec(ctx context.Context, c BGContainer, opts ExecOptions) error {
	var fd int
	var size moby.ConsoleSize

	if opts.TTY && !opts.Detach {
		fd = int(os.Stdin.Fd())
		size = d.execConsoleSize(fd)
	}

	workdir := opts.Workdir
	if workdir == "" {
		workdir = c.Workdir
	}

	created, err := d.client.ExecCreate(ctx, c.ID, moby.ExecCreateOptions{
		Cmd:          opts.Argv,
		Env:          opts.Env,
		User:         c.user,
		WorkingDir:   workdir,
		TTY:          opts.TTY,
		ConsoleSize:  size,
		AttachStdin:  opts.Interactive && !opts.Detach,
		AttachStdout: !opts.Detach,
		AttachStderr: !opts.Detach,
	})
	if err != nil {
		return bgDaemonError("create terminal in", c.UUID, err)
	}

	if opts.Detach {
		_, err := d.client.ExecStart(ctx, created.ID, moby.ExecStartOptions{Detach: true, TTY: opts.TTY})
		if err != nil {
			return bgDaemonError("start command in", c.UUID, err)
		}

		return nil
	}

	if opts.TTY && opts.Interactive {
		state, err := d.makeRaw(fd)
		if err != nil {
			return fmt.Errorf("set terminal raw mode: %w", err)
		}

		if state != nil {
			defer func() { _ = term.Restore(fd, state) }()
		}
	}

	stream, err := d.client.ExecAttach(ctx, created.ID, moby.ExecAttachOptions{TTY: opts.TTY, ConsoleSize: size})
	if err != nil {
		return bgDaemonError("attach terminal in", c.UUID, err)
	}

	if err := d.streamBGExec(ctx, created.ID, fd, &stream.HijackedResponse, opts); err != nil {
		return err
	}

	return d.execExitStatus(ctx, c.UUID, created.ID)
}

func (d *Docker) execConsoleSize(fd int) moby.ConsoleSize {
	w, h, err := d.getTTYSize(fd)
	if err == nil && w > 0 && h > 0 {
		return moby.ConsoleSize{Height: uint(h), Width: uint(w)}
	}

	return moby.ConsoleSize{}
}

func (d *Docker) streamBGExec(
	ctx context.Context,
	id string,
	fd int,
	stream *moby.HijackedResponse,
	opts ExecOptions,
) error {
	streamCtx, cancel := context.WithCancelCause(ctx)
	closeStream := sync.OnceFunc(stream.Close)
	stopClose := context.AfterFunc(streamCtx, closeStream)
	var joinInput, joinResize func()

	defer func() {
		cancel(nil)
		stopClose()
		closeStream()

		if joinResize != nil {
			joinResize()
		}

		if joinInput != nil {
			joinInput()
		}
	}()

	if opts.Interactive {
		var err error
		joinInput, err = d.startBGExecInput(streamCtx, cancel, stream)
		if err != nil {
			return fmt.Errorf("prepare background stdin: %w", err)
		}
	}

	if opts.TTY {
		joinResize = d.watchExecTTY(streamCtx, id, fd)
	}

	err := d.copyBGExecOutput(streamCtx, stream.Reader, opts)

	// Freeze the cause before teardown. Closing idle stdin must not replace the child status.
	cancel(nil)

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if cause := context.Cause(streamCtx); cause != context.Canceled {
		return cause
	}

	if err != nil {
		return fmt.Errorf("read background terminal: %w", err)
	}

	return nil
}

func (d *Docker) watchExecTTY(ctx context.Context, id string, fd int) func() {
	resize := make(chan os.Signal, 1)
	signal.Notify(resize, syscall.SIGWINCH)
	resizeDone := make(chan struct{})

	go func() {
		defer close(resizeDone)

		if d.resizeGoroutineHook != nil {
			defer d.resizeGoroutineHook()
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-resize:
				d.resizeExecTTY(ctx, id, fd)
			}
		}
	}()

	d.resizeExecTTY(ctx, id, fd)

	return func() {
		signal.Stop(resize)
		<-resizeDone
	}
}

// startBGExecInput returns a join function for use after canceling ctx and closing the stream.
// A blocking injected reader must support Close interrupting Read.
func (d *Docker) startBGExecInput(
	ctx context.Context,
	fail context.CancelCauseFunc,
	stream *moby.HijackedResponse,
) (func(), error) {
	stdin := d.stdin
	var cleanup func()
	var closer io.Closer

	if file, ok := stdin.(*os.File); ok {
		// Poll the real stdin (including pipes) without changing its flags or closing it.
		polled, stop, err := newSSHPollFile(ctx, file)
		if err != nil {
			return nil, err
		}

		stdin, cleanup = sshFileInput{polled}, stop
	} else {
		closer, _ = stdin.(io.Closer)
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		// Destination write errors do not override the child's exit status.
		if _, err := io.Copy(stream.Conn, bgExecStdin{stdin, fail}); err == nil {
			// The child may still have output after it receives stdin EOF.
			_ = stream.CloseWrite()
		}
	}()

	return func() {
		if closer != nil {
			_ = closer.Close()
			<-done
		}

		if cleanup != nil {
			<-done
			cleanup()
		}
	}, nil
}

type bgExecStdin struct {
	reader io.Reader
	fail   context.CancelCauseFunc
}

func (r bgExecStdin) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil && err != io.EOF {
		// Report the source failure before any destination write can block or fail.
		r.fail(fmt.Errorf("read background stdin: %w", err))
	}

	return n, err
}

func (d *Docker) copyBGExecOutput(ctx context.Context, src io.Reader, opts ExecOptions) error {
	stdout, cleanup, err := bgExecOutputWriter(ctx, d.stdout)
	if err != nil {
		return err
	}
	defer cleanup()

	if opts.TTY {
		_, err := io.Copy(stdout, src)

		return err
	}

	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	stderr, cleanup, err = bgExecOutputWriter(ctx, stderr)
	if err != nil {
		return err
	}
	defer cleanup()

	_, err = stdcopy.StdCopy(stdout, stderr, src)

	return err
}

func bgExecOutputWriter(ctx context.Context, dst io.Writer) (io.Writer, func(), error) {
	file, ok := dst.(*os.File)
	if !ok {
		return dst, func() {}, nil
	}

	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}

	if info.Mode()&os.ModeNamedPipe == 0 {
		return dst, func() {}, nil
	}

	polled, cleanup, err := newSSHPollFile(ctx, file)
	if err != nil {
		return nil, nil, err
	}

	return sshPipeOutput{polled}, cleanup, nil
}

func (d *Docker) resizeExecTTY(ctx context.Context, id string, fd int) {
	if size := d.execConsoleSize(fd); size.Width != 0 && size.Height != 0 {
		resizeCtx, cancel := WithPreflightTimeout(ctx)
		defer cancel()
		_, _ = d.client.ExecResize(resizeCtx, id, moby.ExecResizeOptions(size))
	}
}

func (d *Docker) execExitStatus(ctx context.Context, uuid, id string) error {
	inspectCtx, cancel := WithPreflightTimeout(ctx)
	defer cancel()

	for {
		result, err := d.client.ExecInspect(inspectCtx, id, moby.ExecInspectOptions{})
		if err != nil {
			return bgDaemonError("inspect terminal exit in", uuid, err)
		}

		if !result.Running {
			if result.ExitCode != 0 {
				return &ExitError{Code: result.ExitCode}
			}

			return nil
		}

		select {
		case <-inspectCtx.Done():
			return fmt.Errorf("waiting for terminal exit in %s: %w", uuid, inspectCtx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}
