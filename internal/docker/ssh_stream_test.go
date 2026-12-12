package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"runtime/pprof"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	moby "github.com/moby/moby/client"
	"golang.org/x/sys/unix"
)

func TestRelaySSH(t *testing.T) {
	t.Parallel()
	clientBytes := []byte{0x00, 0x7f, 0xff}
	serverBytes := []byte{0x81, 0x00, 0xfe, 0x91}
	frames := sshDockerFrame(stdcopy.Stdout, serverBytes[:2])
	frames = append(frames, sshDockerFrame(stdcopy.Stderr, []byte("diagnostic\n"))...)
	frames = append(frames, sshDockerFrame(stdcopy.Stdout, serverBytes[2:])...)

	ctx, stream, peer := newSSHTestStream(t)
	stdinEOF := make(chan struct{})
	stream.Conn = bgHalfCloseConn{Conn: stream.Conn, eof: stdinEOF}

	// Model the SDK reader having consumed part of a frame before the relay starts.
	const buffered = 3
	stream.Reader = bufio.NewReader(io.MultiReader(bytes.NewReader(frames[:buffered]), stream.Conn))
	if _, err := stream.Reader.Peek(buffered); err != nil {
		t.Fatal(err)
	}

	received := make([]byte, len(clientBytes))
	peerResult := make(chan error, 1)

	go func() {
		defer peer.Close()

		if _, err := io.ReadFull(peer, received); err != nil {
			peerResult <- err

			return
		}

		select {
		case <-stdinEOF:
		case <-ctx.Done():
			peerResult <- ctx.Err()

			return
		}

		for _, part := range [][]byte{frames[buffered:9], frames[9:17], frames[17:]} {
			if _, err := peer.Write(part); err != nil {
				peerResult <- err

				return
			}
		}

		peerResult <- nil
	}()

	var out, diagnostics bytes.Buffer
	if err := relaySSH(ctx, stream, bytes.NewReader(clientBytes), &out, &diagnostics); err != nil {
		t.Fatal(err)
	}

	if err := <-peerResult; err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(received, clientBytes) || !bytes.Equal(out.Bytes(), serverBytes) {
		t.Fatal("altered SSH bytes")
	}

	if diagnostics.String() != "diagnostic\n" {
		t.Fatal(diagnostics.String())
	}
}

func TestRelaySSHShutdown(t *testing.T) {
	t.Parallel()

	t.Run("remote EOF with idle inherited stdin", func(t *testing.T) {
		t.Parallel()
		testRelaySSHIdleInput(t, false)
	})

	t.Run("cancellation with idle inherited stdin", func(t *testing.T) {
		t.Parallel()
		testRelaySSHIdleInput(t, true)
	})

	inputErr := errors.New("input failed")
	outputErr := errors.New("output failed")

	for _, tt := range []struct {
		name        string
		stdinErr    error
		stdout      io.Writer
		frame       []byte
		wantErr     error
		wantMessage string
	}{
		{name: "input error", stdinErr: inputErr, stdout: io.Discard, wantErr: inputErr},
		{
			name:    "output error",
			stdout:  sshFailedWriter{err: outputErr},
			frame:   sshDockerFrame(stdcopy.Stdout, []byte{0x00, 0xff}),
			wantErr: outputErr,
		},
		{
			name:        "Docker system error",
			stdout:      io.Discard,
			frame:       sshDockerFrame(stdcopy.Systemerr, []byte("startup failed")),
			wantMessage: "error from daemon in stream: startup failed",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, stream, peer := newSSHTestStream(t)
			stdin, writer := io.Pipe()
			defer func() {
				_ = writer.Close()
				_ = stdin.Close()
			}()

			var input io.Reader = stdin
			if tt.stdinErr != nil {
				input = iotest.ErrReader(tt.stdinErr)
			}

			if tt.frame != nil {
				stream.Reader = bufio.NewReader(io.MultiReader(bytes.NewReader(tt.frame), stream.Conn))
			}

			var diagnostics bytes.Buffer
			result := make(chan error, 1)

			go func() {
				result <- relaySSH(ctx, stream, input, tt.stdout, &diagnostics)
			}()

			err := awaitSSHRelay(t, ctx, result)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got %v, want %v", err, tt.wantErr)
				}
			case err == nil || !strings.Contains(err.Error(), tt.wantMessage):
				t.Fatalf("got %v, want %q", err, tt.wantMessage)
			}

			if diagnostics.Len() != 0 {
				t.Fatalf("unexpected stderr: %q", diagnostics.String())
			}

			if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("connection not closed: %v", err)
			}
		})
	}
}

func testRelaySSHIdleInput(t *testing.T, cancelRelay bool) {
	t.Helper()
	deadline, stream, peer := newSSHTestStream(t)
	ctx, cancel := context.WithCancel(deadline)
	defer cancel()

	// Unlike os.Pipe, os.NewFile on a blocking descriptor models inherited fd 0.
	var fds [2]int
	if err := unix.Pipe(fds[:]); err != nil {
		t.Fatal(err)
	}

	stdin := os.NewFile(uintptr(fds[0]), "inherited-stdin")
	writer := os.NewFile(uintptr(fds[1]), "stdin-writer")
	defer stdin.Close()
	defer writer.Close()

	if err := stdin.SetReadDeadline(time.Time{}); !errors.Is(err, os.ErrNoDeadline) {
		t.Fatalf("expected blocking stdin, got %v", err)
	}

	result := make(chan error, 1)
	const relayLabel = "ssh-relay-idle-stdin"

	go func() {
		var err error

		pprof.Do(ctx, pprof.Labels(relayLabel, t.Name()), func(ctx context.Context) {
			err = relaySSH(ctx, stream, stdin, io.Discard, io.Discard)
		})

		result <- err
	}()

	// Synchronize with the input pump, then leave the input writer open and idle.
	if _, err := writer.Write([]byte{0xff}); err != nil {
		t.Fatal(err)
	}

	var got [1]byte
	if _, err := io.ReadFull(peer, got[:]); err != nil {
		t.Fatal(err)
	}

	if got[0] != 0xff {
		t.Fatalf("relayed stdin = %x, want ff", got)
	}

	if cancelRelay {
		cancel()
		cancelErr := awaitSSHRelay(t, deadline, result)

		if !errors.Is(cancelErr, context.Canceled) {
			t.Fatal(cancelErr)
		}

		if _, err := peer.Read(got[:]); !errors.Is(err, io.EOF) {
			t.Fatalf("connection not closed: %v", err)
		}
	} else {
		peer.Close()

		if err := awaitSSHRelay(t, deadline, result); err != nil {
			t.Fatal(err)
		}
	}

	// A relay that merely returns without joining a blocked input pump is also broken.
	var profile bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
		t.Fatal(err)
	}

	for stack := range strings.SplitSeq(profile.String(), "\n\n") {
		if strings.Contains(stack, relayLabel+`":"`+t.Name()) && strings.Contains(stack, "relaySSH") {
			t.Fatalf("relay left a goroutine running:\n%s", stack)
		}
	}
}

func newSSHTestStream(t *testing.T) (context.Context, *moby.HijackedResponse, net.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	conn, peer := net.Pipe()
	t.Cleanup(func() {
		conn.Close()
		peer.Close()
	})

	deadline, _ := ctx.Deadline()
	if err := peer.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	stream := moby.NewHijackedResponse(conn, "")

	return ctx, &stream, peer
}

func awaitSSHRelay(t *testing.T, deadline context.Context, result <-chan error) error {
	t.Helper()

	select {
	case err := <-result:
		return err
	case <-deadline.Done():
		t.Fatal("relay did not finish before deadline")

		return nil
	}
}

func sshDockerFrame(stream stdcopy.StdType, payload []byte) []byte {
	var header [8]byte
	header[0] = byte(stream)
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))

	return append(header[:], payload...)
}

type sshFailedWriter struct{ err error }

func (w sshFailedWriter) Write([]byte) (int, error) {
	return 0, w.err
}
