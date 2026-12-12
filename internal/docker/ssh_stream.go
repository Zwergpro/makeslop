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

// relaySSH owns stream and is the sole reader of stdin during the relay. A
// blocking stdin other than *os.File must have a Close that interrupts Read.
func relaySSH(ctx context.Context, stream *moby.HijackedResponse, stdin io.Reader, stdout, stderr io.Writer) error {
	// Stop the input pump only after selecting the outcome so that an error
	// caused by teardown cannot replace the original result.
	inputCtx, stopInput := context.WithCancel(context.Background())
	var pumps sync.WaitGroup
	defer func() {
		stopInput()
		stream.Close()
		pumps.Wait()
	}()

	if err := ctx.Err(); err != nil {
		return err
	}

	inputDone := make(chan error, 1)
	outputDone := make(chan error, 1)

	pumps.Go(func() {
		err := copySSHInput(inputCtx, stream.Conn, stdin)
		if err == nil {
			err = stream.CloseWrite()
		}

		inputDone <- err
	})

	pumps.Go(func() {
		_, err := stdcopy.StdCopy(stdout, stderr, stream.Reader)
		outputDone <- err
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
		raw, err := input.SyscallConn()
		if err != nil {
			return err
		}

		wake, signal, err := os.Pipe()
		if err != nil {
			return err
		}
		defer wake.Close()
		defer signal.Close()

		stop := context.AfterFunc(ctx, func() { signal.Close() })
		defer stop()

		src = sshFileInput{ctx: ctx, file: input, raw: raw, wakeFD: int32(wake.Fd())}
	case io.ReadCloser:
		stop := context.AfterFunc(ctx, func() { _ = input.Close() })
		defer stop()
	}

	_, err := io.Copy(dst, src)

	return err
}

type sshFileInput struct {
	ctx    context.Context
	file   *os.File
	raw    syscall.RawConn
	wakeFD int32
}

func (r sshFileInput) Read(p []byte) (int, error) {
	// Closing inherited stdin does not reliably wake a blocking read. Wait
	// for data or shutdown without changing the file description's flags.
	var pollErr error

	err := r.raw.Control(func(fd uintptr) {
		fds := [...]unix.PollFd{
			{Fd: int32(fd), Events: unix.POLLIN},
			{Fd: r.wakeFD, Events: unix.POLLIN},
		}

		for {
			_, pollErr = unix.Poll(fds[:], -1)
			if pollErr != unix.EINTR {
				return
			}
		}
	})
	if err != nil {
		return 0, err
	}

	if pollErr != nil {
		return 0, pollErr
	}

	if err := r.ctx.Err(); err != nil {
		return 0, err
	}

	return r.file.Read(p)
}
