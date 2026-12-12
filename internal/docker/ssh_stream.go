package docker

import (
	"context"
	"io"
	"os"
	"sync"
	"syscall"

	"github.com/moby/moby/api/pkg/stdcopy"
	moby "github.com/moby/moby/client"
	"golang.org/x/sys/unix"
)

// relaySSH owns stream and exclusively reads stdin and writes the SSH stdout
// pipe. A blocking non-file stdin needs a Close that interrupts Read. Writes
// other than to the SSH stdout file pipe must return on their own.
func relaySSH(ctx context.Context, stream *moby.HijackedResponse, stdin io.Reader, stdout, stderr io.Writer) error {
	// Stop the pumps only after selecting the outcome so that an error
	// caused by teardown cannot replace the original result.
	pumpCtx, stopPumps := context.WithCancel(context.Background())
	var pumps sync.WaitGroup
	defer func() {
		stopPumps()
		stream.Close()
		pumps.Wait()
	}()

	if err := ctx.Err(); err != nil {
		return err
	}

	inputDone := make(chan error, 1)
	outputDone := make(chan error, 1)

	pumps.Go(func() {
		err := copySSHInput(pumpCtx, stream.Conn, stdin)
		if err == nil {
			err = stream.CloseWrite()
		}

		inputDone <- err
	})

	pumps.Go(func() {
		outputDone <- copySSHOutput(pumpCtx, stdout, stderr, stream.Reader)
	})

	select {
	case err := <-inputDone:
		if err != nil {
			return err
		}
	case err := <-outputDone:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}

	// A clean client EOF half-closes the input; the server can still send a reply.
	select {
	case err := <-outputDone:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func copySSHInput(ctx context.Context, dst io.Writer, src io.Reader) error {
	switch input := src.(type) {
	case *os.File:
		polled, cleanup, err := newSSHPollFile(ctx, input)
		if err != nil {
			return err
		}
		defer cleanup()

		src = sshFileInput{polled}
	case io.ReadCloser:
		stop := context.AfterFunc(ctx, func() { _ = input.Close() })
		defer stop()
	}

	_, err := io.Copy(dst, src)

	return err
}

func copySSHOutput(ctx context.Context, stdout, stderr io.Writer, src io.Reader) error {
	if file, ok := stdout.(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			return err
		}

		if info.Mode()&os.ModeNamedPipe != 0 {
			polled, cleanup, err := newSSHPollFile(ctx, file)
			if err != nil {
				return err
			}
			defer cleanup()

			stdout = sshPipeOutput{polled}
		}
	}

	_, err := stdcopy.StdCopy(stdout, stderr, src)

	return err
}

type sshPollFile struct {
	ctx    context.Context
	file   *os.File
	raw    syscall.RawConn
	wakeFD int32
}

func newSSHPollFile(ctx context.Context, file *os.File) (sshPollFile, func(), error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return sshPollFile{}, nil, err
	}

	wake, signal, err := os.Pipe()
	if err != nil {
		return sshPollFile{}, nil, err
	}

	stop := context.AfterFunc(ctx, func() { signal.Close() })
	cleanup := func() {
		stop()
		signal.Close()
		wake.Close()
	}

	return sshPollFile{ctx: ctx, file: file, raw: raw, wakeFD: int32(wake.Fd())}, cleanup, nil
}

// wait polls for I/O or shutdown without closing the caller's file or changing
// its flags. Closing the private wake pipe's write end makes poll report HUP.
func (f sshPollFile) wait(events int16) error {
	var pollErr error

	err := f.raw.Control(func(fd uintptr) {
		fds := [...]unix.PollFd{
			{Fd: int32(fd), Events: events},
			{Fd: f.wakeFD, Events: unix.POLLIN},
		}

		for {
			_, pollErr = unix.Poll(fds[:], -1)
			if pollErr != unix.EINTR {
				return
			}
		}
	})
	if err != nil {
		return err
	}

	if pollErr != nil {
		return pollErr
	}

	return f.ctx.Err()
}

type sshFileInput struct{ sshPollFile }

func (r sshFileInput) Read(p []byte) (int, error) {
	if err := r.wait(unix.POLLIN); err != nil {
		return 0, err
	}

	return r.file.Read(p)
}

type sshPipeOutput struct{ sshPollFile }

func (w sshPipeOutput) Write(p []byte) (int, error) {
	// POLLOUT does not mean a whole Docker frame fits. Use at most the
	// POSIX minimum PIPE_BUF per write so a ready pipe with no other writers
	// can accept each chunk without blocking.
	const pipeChunk = 512
	var written int

	for written < len(p) {
		if err := w.wait(unix.POLLOUT); err != nil {
			return written, err
		}

		n, err := w.file.Write(p[written:min(written+pipeChunk, len(p))])
		written += n

		if err != nil {
			return written, err
		}
	}

	return written, nil
}
