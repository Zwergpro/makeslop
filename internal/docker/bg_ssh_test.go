package docker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
	"golang.org/x/term"
)

type bgSSHClient struct {
	bgExecClient
	stream         *moby.HijackedResponse
	attachErr      error
	execInspectErr error
	attachedID     string
	exitInspects   []string
	detachedStarts int
}

func (f *bgSSHClient) ExecStart(
	_ context.Context,
	_ string,
	_ moby.ExecStartOptions,
) (moby.ExecStartResult, error) {
	f.detachedStarts++

	return moby.ExecStartResult{}, errors.New("unexpected separate exec start")
}

func (f *bgSSHClient) ExecAttach(
	_ context.Context,
	id string,
	opts moby.ExecAttachOptions,
) (moby.ExecAttachResult, error) {
	f.attachedID = id
	f.attachOpts = opts

	if f.attachErr != nil {
		return moby.ExecAttachResult{}, f.attachErr
	}

	return moby.ExecAttachResult{HijackedResponse: *f.stream}, nil
}

func (f *bgSSHClient) ExecInspect(
	_ context.Context,
	id string,
	_ moby.ExecInspectOptions,
) (moby.ExecInspectResult, error) {
	f.exitInspects = append(f.exitInspects, id)

	return moby.ExecInspectResult{ExitCode: f.status}, f.execInspectErr
}

func newBGSSHClient() *bgSSHClient {
	return &bgSSHClient{bgExecClient: bgExecClient{bgIdentityClient: bgIdentityClient{
		result: bgInspection(testBGUUID, "running"),
	}}}
}

type bgSSHTestWriter func([]byte) (int, error)

func (w bgSSHTestWriter) Write(p []byte) (int, error) {
	return w(p)
}

func TestSSHProxyBG(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ name, target, user string }{
		{name: "UUID", target: testBGUUID, user: "1000"},
		{name: "alias", target: "backend", user: "user"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, stream, peer := newSSHTestStream(t)
			stdinEOF := make(chan struct{})
			stream.Conn = bgHalfCloseConn{Conn: stream.Conn, eof: stdinEOF}
			f := newBGSSHClient()
			f.stream = stream
			f.result.Container.Config.User = tt.user

			if tt.target == "backend" {
				f.result.Container.Config.Labels[bgNameLabel] = "backend"
				f.items = []container.Summary{bgNamedSummary(testBGUUID, "daemon-id", "backend")}
			}

			d := &Docker{
				client: f,
				isTTYFn: func() bool {
					t.Error("checked for a TTY")

					return false
				},
				makeRaw: func(int) (*term.State, error) {
					t.Error("set raw mode")

					return nil, nil
				},
				getTTYSize: func(int) (int, int, error) {
					t.Error("read TTY size")

					return 0, 0, nil
				},
				resizeGoroutineHook: func() { t.Error("started terminal resize hook") },
			}

			const request, reply, diagnostic = "\x00request\xff", "\x00reply\xff", "server diagnostic\n"
			input := make([]byte, len(request))
			peerDone := make(chan error, 1)

			var stdout, stderr bytes.Buffer
			stderrForwarded := make(chan struct{}, 1)
			stderrWriter := bgSSHTestWriter(func(p []byte) (int, error) {
				n, err := stderr.Write(p)
				select {
				case stderrForwarded <- struct{}{}:
				default:
				}

				return n, err
			})

			go func() {
				defer peer.Close()
				if _, err := io.ReadFull(peer, input); err != nil {
					peerDone <- err

					return
				}

				select {
				case <-stdinEOF:
				case <-ctx.Done():
					peerDone <- ctx.Err()

					return
				}

				if _, err := peer.Write(sshDockerFrame(stdcopy.Stderr, []byte(diagnostic))); err != nil {
					peerDone <- err

					return
				}

				select {
				case <-stderrForwarded:
				case <-ctx.Done():
					peerDone <- errors.New("stderr was not forwarded before remote EOF")

					return
				}

				_, err := peer.Write(sshDockerFrame(stdcopy.Stdout, []byte(reply)))
				peerDone <- err
			}()

			if err := d.SSHProxyBG(ctx, tt.target, strings.NewReader(request), &stdout, stderrWriter); err != nil {
				t.Fatal(err)
			}

			if err := <-peerDone; err != nil {
				t.Fatal(err)
			}

			if string(input) != request || stdout.String() != reply || stderr.String() != diagnostic {
				t.Fatalf("streams: stdin %q, stdout %q, stderr %q", input, &stdout, &stderr)
			}

			if f.inspectCalls != 1 || f.inspected != "makeslop-"+testBGUUID {
				t.Fatalf("target inspection: %d calls for %q", f.inspectCalls, f.inspected)
			}

			wantLists := 0
			if tt.target == "backend" {
				wantLists = 1
			}

			if f.listCalls != wantLists {
				t.Fatalf("target %q: %d list calls, want %d", tt.target, f.listCalls, wantLists)
			}

			if f.execID != "daemon-id" || f.opts.User != tt.user || f.opts.WorkingDir != "/workspace/demo" {
				t.Fatalf("exec in %q: %+v", f.execID, f.opts)
			}

			if !slices.Equal(f.opts.Cmd, []string{"sshd", "-i", "-e"}) || len(f.opts.Env) != 0 {
				t.Fatalf("exec argv %q, environment overrides %q", f.opts.Cmd, f.opts.Env)
			}

			if !f.opts.AttachStdin || !f.opts.AttachStdout || !f.opts.AttachStderr {
				t.Fatal("missing stream")
			}

			if f.opts.Privileged || f.opts.TTY || f.opts.ConsoleSize != (moby.ConsoleSize{}) || f.resizedID != "" {
				t.Fatalf("exec options: %+v; resized exec %q", f.opts, f.resizedID)
			}

			if f.detachedStarts != 0 || f.attachedID != "exec-id" || f.attachOpts != (moby.ExecAttachOptions{}) {
				t.Fatalf("attach %q: %+v, separate starts %d", f.attachedID, f.attachOpts, f.detachedStarts)
			}

			if !slices.Equal(f.exitInspects, []string{"exec-id"}) {
				t.Fatalf("exec exit inspections: %v", f.exitInspects)
			}
		})
	}

	for _, tt := range []struct {
		name, target, want string
		change             func(*bgSSHClient)
	}{
		{name: "missing alias", target: "missing", want: "not found"},
		{
			name: "missing UUID", target: testBGUUID, want: "not found",
			change: func(f *bgSSHClient) { f.inspectErr = errdefs.ErrNotFound },
		},
		{
			name: "ambiguous alias", target: "backend", want: "ambiguous",
			change: func(f *bgSSHClient) {
				f.items = append(f.items, bgNamedSummary(secondBGUUID, "other-id", "backend"))
			},
		},
		{
			name: "stale alias", target: "backend", want: "changed identity",
			change: func(f *bgSSHClient) { f.result.Container.ID = "replacement-id" },
		},
		{
			name: "mismatched container label", target: testBGUUID, want: "not found",
			change: func(f *bgSSHClient) { f.result.Container.Config.Labels[bgUUIDLabel] = secondBGUUID },
		},
		{
			name: "stopped", target: testBGUUID, want: `state "exited"`,
			change: func(f *bgSSHClient) { f.result = bgInspection(testBGUUID, "exited") },
		},
		{
			name: "paused", target: testBGUUID, want: "not ready",
			change: func(f *bgSSHClient) { f.result.Container.State.Paused = true },
		},
		{
			name: "restarting", target: testBGUUID, want: "not ready",
			change: func(f *bgSSHClient) { f.result.Container.State.Restarting = true },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newBGSSHClient()
			f.result.Container.Config.Labels[bgNameLabel] = "backend"
			f.items = []container.Summary{bgNamedSummary(testBGUUID, "daemon-id", "backend")}

			if tt.change != nil {
				tt.change(f)
			}

			assertSSHProxyRejected(t, f, tt.target, tt.want)

			if f.listCalls > 1 || f.inspectCalls > 1 || tt.target == testBGUUID && f.listCalls != 0 {
				t.Fatalf("retried identity: %d list calls, %d inspections", f.listCalls, f.inspectCalls)
			}
		})
	}

	for _, user := range []string{"", ":group", "root", "root:group", "0", "0:1000", "00", "+0:group", "-0"} {
		t.Run("non-root user required/"+user, func(t *testing.T) {
			t.Parallel()
			f := newBGSSHClient()
			f.result.Container.Config.User = user
			assertSSHProxyRejected(t, f, testBGUUID, "non-root")
		})
	}
}

func assertSSHProxyRejected(t *testing.T, f *bgSSHClient, target, want string) {
	t.Helper()
	d := &Docker{client: f}
	err := d.SSHProxyBG(t.Context(), target, strings.NewReader(""), io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("target %q: got %v, want %q", target, err, want)
	}

	reachedExec := f.execID != "" || f.attachedID != "" || f.detachedStarts != 0 || len(f.exitInspects) != 0
	if reachedExec {
		t.Fatalf(
			"rejected target reached exec: create %q, attach %q, separate starts %d, inspect %v",
			f.execID, f.attachedID, f.detachedStarts, f.exitInspects,
		)
	}
}

func TestSSHProxyBGErrors(t *testing.T) {
	t.Parallel()
	const missing = `exec: "sshd": executable file not found in $PATH`
	const hint = "background image must have sshd on PATH"
	const hintLine = "makeslop: background image must have sshd on PATH\n"
	startupErr := errors.New("OCI runtime exec failed: " + missing)
	daemonErr := errors.New("daemon unavailable")

	for _, tt := range []struct {
		name                             string
		createErr, attachErr, inspectErr error
		stderr                           []string
		systemErr                        string
		code                             int
		wantErr                          error
		wantHint                         bool
		wantStderrSuffix                 string
	}{
		{name: "create failure", createErr: daemonErr, wantErr: daemonErr},
		{name: "attach failure", attachErr: daemonErr, wantErr: daemonErr},
		{name: "create missing sshd", createErr: startupErr, wantErr: startupErr, wantHint: true},
		{name: "attach missing sshd", attachErr: startupErr, wantErr: startupErr, wantHint: true},
		{
			name: "split missing sshd on stderr with newline", code: 127, wantHint: true,
			stderr:           []string{"OCI runtime exec failed: " + missing[:22], missing[22:] + "\n"},
			wantStderrSuffix: hintLine,
		},
		{
			name: "split missing sshd on stderr without newline", code: 127, wantHint: true,
			stderr:           []string{"OCI runtime exec failed: " + missing[:22], missing[22:]},
			wantStderrSuffix: "\n" + hintLine,
		},
		{name: "missing sshd in daemon system frame", systemErr: startupErr.Error(), wantHint: true},
		{name: "missing sshd without an exit code", stderr: []string{missing + "\n"}, wantHint: true},
		{
			name: "missing sshd and failed exit inspection", stderr: []string{missing + "\n"},
			inspectErr: daemonErr, wantErr: daemonErr, wantHint: true,
		},
		{
			name: "ordinary sshd config error", code: 1,
			stderr: []string{"/etc/ssh/sshd_config: Bad configuration option\n"},
		},
		{
			name: "different executable", code: 127,
			stderr: []string{`exec: "helper": executable file not found in $PATH` + "\n"},
		},
		{name: "inspection failure", inspectErr: daemonErr, wantErr: daemonErr},
		{name: "ordinary nonzero exit", code: 23},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, stream, _ := newSSHTestStream(t)
			var frames []byte

			for _, part := range tt.stderr {
				frames = append(frames, sshDockerFrame(stdcopy.Stderr, []byte(part))...)
			}

			if tt.systemErr != "" {
				frames = append(frames, sshDockerFrame(stdcopy.Systemerr, []byte(tt.systemErr))...)
			}

			stream.Reader = bufio.NewReader(bytes.NewReader(frames))
			f := newBGSSHClient()
			f.stream, f.status = stream, tt.code
			f.createErr, f.attachErr, f.execInspectErr = tt.createErr, tt.attachErr, tt.inspectErr
			d := &Docker{client: f}
			var stdout, stderr bytes.Buffer
			err := d.SSHProxyBG(ctx, testBGUUID, strings.NewReader(""), &stdout, &stderr)
			if err == nil {
				t.Fatal("expected SSH proxy error")
			}

			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("got %v, want error %v preserved", err, tt.wantErr)
			}

			if tt.systemErr != "" && !strings.Contains(err.Error(), tt.systemErr) {
				t.Fatalf("got %v, want daemon message %q", err, tt.systemErr)
			}

			if tt.code != 0 {
				var exit *ExitError
				if !errors.As(err, &exit) || exit.Code != tt.code {
					t.Fatalf("got %v, want *ExitError with code %d", err, tt.code)
				}
			}

			if stdout.Len() != 0 {
				t.Fatalf("unexpected stdout: %q", &stdout)
			}

			drained := tt.createErr == nil && tt.attachErr == nil && tt.systemErr == ""
			if drained && !slices.Equal(f.exitInspects, []string{"exec-id"}) || !drained && len(f.exitInspects) != 0 {
				t.Fatalf("exec exit inspections: %v", f.exitInspects)
			}

			if strings.HasPrefix(err.Error(), "makeslop: ") {
				t.Fatalf("returned error must not include the CLI prefix: %v", err)
			}

			wantStderr := strings.Join(tt.stderr, "") + tt.wantStderrSuffix
			if stderr.String() != wantStderr {
				t.Fatalf("stderr = %q, want %q", &stderr, wantStderr)
			}

			wantHints := 0
			if tt.wantHint {
				wantHints = 1
			}

			if n := strings.Count(err.Error(), hint) + strings.Count(stderr.String(), hint); n != wantHints {
				t.Fatalf("got %d PATH hints, want %d; error %v; stderr %q", n, wantHints, err, &stderr)
			}
		})
	}

	t.Run("caller cancels attached relay", func(t *testing.T) {
		t.Parallel()
		deadline, stream, peer := newSSHTestStream(t)
		ctx, cancel := context.WithCancel(deadline)
		defer cancel()

		stdinEOF := make(chan struct{})
		stream.Conn = bgHalfCloseConn{Conn: stream.Conn, eof: stdinEOF}
		f := newBGSSHClient()
		f.stream = stream
		d := &Docker{client: f}
		var stdout, stderr bytes.Buffer
		result := make(chan error, 1)

		go func() {
			result <- d.SSHProxyBG(ctx, testBGUUID, strings.NewReader(""), &stdout, &stderr)
		}()

		select {
		case <-stdinEOF:
		case <-deadline.Done():
			t.Fatal("relay did not half-close")
		}

		cancel()

		if err := awaitSSHRelay(t, deadline, result); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want cancellation", err)
		}

		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("attached stream was not closed: %v", err)
		}

		if len(f.exitInspects) != 0 || stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("after cancel: exit inspections %v, stdout %q, stderr %q", f.exitInspects, &stdout, &stderr)
		}
	})
}
