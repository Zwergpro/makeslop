package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Zwergpro/makeslop/internal/config"
	"github.com/Zwergpro/makeslop/internal/docker"
)

func TestBGPrune(t *testing.T) {
	const (
		secondUUID = "118009ac-5fec-4c37-a91a-244c91beda77"
		thirdUUID  = "008009ac-5fec-4c37-891a-244c91beda77"
	)

	rows := []docker.BGContainer{
		{UUID: bgTestUUID, ID: "first", Name: "backend", Project: "demo", State: "created"},
		{UUID: "218009ac-5fec-4c37-a91a-244c91beda77", Project: "demo", State: "running"},
		{UUID: secondUUID, ID: "second", Name: "frontend", Project: "Demo", State: "exited"},
		{UUID: "318009ac-5fec-4c37-a91a-244c91beda77", Project: "demo", State: "paused"},
		{UUID: "418009ac-5fec-4c37-a91a-244c91beda77", Project: "Demo", State: "restarting"},
		{UUID: "518009ac-5fec-4c37-a91a-244c91beda77", Project: "demo", State: "removing"},
		{UUID: thirdUUID, ID: "third", Project: "demo", State: "dead"},
	}

	t.Run("all projects without settings", func(t *testing.T) {
		base := t.TempDir()
		writeFile(t, filepath.Join(base, config.SettingsFile), "not-json")
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: rows}
		var stdout, stderr bytes.Buffer

		err := runBGPruneTest(t.Context(), base, p, unreadableBGPruneStdin(t), &stdout, &stderr, "--force")
		if err != nil || stdout.String() != bgTestUUID+"\n"+secondUUID+"\n"+thirdUUID+"\n" || stderr.Len() != 0 {
			t.Fatal(err, stdout.String(), stderr.String())
		}

		if !slices.Equal(p.calls, []string{"ls"}) || !slices.Equal(p.lifecycleTrace, []string{
			"remove:first", "remove:second", "remove:third",
		}) {
			t.Fatal(p.calls, p.lifecycleTrace)
		}
	})

	t.Run("exact current project", func(t *testing.T) {
		base, pwd := t.TempDir(), evalSymlinks(t, t.TempDir())
		t.Chdir(pwd)
		settings := &config.Settings{Workspaces: map[string]config.Workspace{pwd: {Name: "demo"}}}
		if err := config.Save(base, settings); err != nil {
			t.Fatal(err)
		}

		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: rows}
		var stdout, stderr bytes.Buffer
		err := runBGPruneTest(t.Context(), base, p, unreadableBGPruneStdin(t), &stdout, &stderr, "--current", "-f")
		if err != nil || stdout.String() != bgTestUUID+"\n"+thirdUUID+"\n" || stderr.Len() != 0 {
			t.Fatal(err, stdout.String(), stderr.String())
		}

		if !slices.Equal(p.calls, []string{"ls"}) || !slices.Equal(p.lifecycleActions, []docker.BGContainer{
			rows[0], rows[6],
		}) {
			t.Fatal(p.calls, p.lifecycleActions)
		}
	})

	listErr := errors.New("daemon offline")
	for _, tt := range []struct {
		name, arg, wantErr string
		rows               []docker.BGContainer
		listErr            error
		wantCalls          []string
	}{
		{name: "workspace error before listing", arg: "--current", wantErr: "--current:"},
		{name: "extra argument before listing", arg: "backend", wantErr: `unknown command "backend"`},
		{name: "list error", listErr: listErr, wantErr: "daemon offline", wantCalls: []string{"ls"}},
		{name: "no matches", rows: rows[1:2], wantCalls: []string{"ls"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			t.Chdir(t.TempDir())
			p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: tt.rows, listErr: tt.listErr}
			var stdout, stderr bytes.Buffer
			args := strings.Fields(tt.arg)
			err := runBGPruneTest(t.Context(), base, p, unreadableBGPruneStdin(t), &stdout, &stderr, args...)
			if tt.wantErr == "" {
				if err != nil || stderr.Len() != 0 {
					t.Fatal(err, stderr.String())
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got error %v, want %q", err, tt.wantErr)
			}

			if tt.listErr != nil && !errors.Is(err, tt.listErr) {
				t.Fatalf("list error not propagated: %v", err)
			}

			if stdout.Len() != 0 || !slices.Equal(p.calls, tt.wantCalls) || len(p.lifecycleTrace) != 0 {
				t.Fatal(stdout.String(), p.calls, p.lifecycleTrace)
			}
		})
	}

	t.Run("one snapshot before confirmation", func(t *testing.T) {
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: rows}
		var stdout, stderr bytes.Buffer
		in := bgPruneTestReader(func(buf []byte) (int, error) {
			prompted := strings.Contains(stderr.String(), "[y/N]")
			if !prompted || !slices.Equal(p.calls, []string{"ls"}) || len(p.lifecycleActions) != 0 {
				t.Fatal(stderr.String(), p.calls, p.lifecycleActions)
			}

			p.rows = []docker.BGContainer{{UUID: "618009ac-5fec-4c37-a91a-244c91beda77", ID: "new", State: "exited"}}

			return copy(buf, "yes\n"), nil
		})

		err := runBGPruneTest(t.Context(), t.TempDir(), p, in, &stdout, &stderr)
		if err != nil || stdout.String() != bgTestUUID+"\n"+secondUUID+"\n"+thirdUUID+"\n" {
			t.Fatal(err, stdout.String(), stderr.String())
		}

		want := []docker.BGContainer{rows[0], rows[2], rows[6]}
		if !slices.Equal(p.calls, []string{"ls"}) || !slices.Equal(p.lifecycleActions, want) {
			t.Fatal(p.calls, p.lifecycleActions)
		}

		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		const prompt = "Remove 3 stopped makeslop containers and their writable layers? [y/N]"
		if len(lines) != 5 || lines[4] != prompt {
			t.Fatal(stderr.String())
		}

		for i, row := range want {
			if !strings.HasPrefix(lines[i+1], row.UUID+"  ") {
				t.Fatal(stderr.String())
			}
		}
	})

	t.Run("partial failure under force and quiet", func(t *testing.T) {
		p := &bgCLIProbe{
			fakeDocker: newFakeDocker(0, false),
			rows:       []docker.BGContainer{rows[0], rows[2]},
			onLifecycleAction: func(_ context.Context, id string) error {
				if id == "first" {
					return errors.New("container running")
				}

				return nil
			},
		}
		var stdout, stderr bytes.Buffer
		err := runBGPruneTest(t.Context(), t.TempDir(), p, unreadableBGPruneStdin(t), &stdout, &stderr, "-f", "--quiet")
		code := exitCodeFromError(err, &stderr)
		forceFlags := p.removeForces

		if code != 1 || stdout.String() != secondUUID+"\n" || !strings.Contains(stderr.String(), bgTestUUID) {
			t.Fatal(code, stdout.String(), stderr.String())
		}

		if !slices.Equal(forceFlags, []bool{false, false}) {
			t.Fatal(forceFlags)
		}

		if !slices.Equal(p.lifecycleActions, p.rows) || strings.Contains(stderr.String(), "[y/N]") {
			t.Fatal(p.lifecycleActions, stderr.String())
		}
	})

	t.Run("cancel between removals", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		p := &bgCLIProbe{
			fakeDocker: newFakeDocker(0, false),
			rows:       rows,
			onLifecycleAction: func(context.Context, string) error {
				cancel()

				return nil
			},
		}
		var stdout, stderr bytes.Buffer
		err := runBGPruneTest(ctx, t.TempDir(), p, unreadableBGPruneStdin(t), &stdout, &stderr, "-f")
		if !errors.Is(err, context.Canceled) || stdout.String() != bgTestUUID+"\n" || stderr.Len() != 0 {
			t.Fatal(err, stdout.String(), stderr.String())
		}

		if !slices.Equal(p.lifecycleActions, rows[:1]) {
			t.Fatal(p.lifecycleActions)
		}
	})
}

func TestBGPruneConfirmation(t *testing.T) {
	row := docker.BGContainer{
		UUID: bgTestUUID, ID: "daemon-id", Name: "back\tend", Project: "de\x1bmo\n", State: "exited", Image: "dev",
	}
	readErr := errors.New("stdin failed")
	wantPreview := "UUID                                  NAME      PROJECT  STATE\n" +
		bgTestUUID + "  back?end  de?mo?   exited\n" +
		"Remove 1 stopped makeslop container and its writable layer? [y/N]\n"

	for _, tt := range []struct {
		name, reply string
		readErr     error
		wantErr     error
		confirmed   bool
	}{
		{name: "trimmed Y", reply: " Y \n", confirmed: true},
		{name: "mixed case yes", reply: "YeS\n", confirmed: true},
		{name: "yes at EOF", reply: "yes", confirmed: true},
		{name: "first line only", reply: "no\nyes\n"},
		{name: "blank", reply: " \t\n"},
		{name: "empty EOF", wantErr: io.EOF},
		{name: "yes with read error", reply: "yes", readErr: readErr, wantErr: readErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: []docker.BGContainer{row}}
			var stdout, stderr bytes.Buffer
			var in io.Reader = strings.NewReader(tt.reply)
			if tt.readErr != nil {
				in = bgPruneTestReader(func(buf []byte) (int, error) { return copy(buf, tt.reply), tt.readErr })
			}

			err := runBGPruneTest(t.Context(), t.TempDir(), p, in, &stdout, &stderr, "--quiet")
			removed := p.lifecycleActions
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("got error %v, want %v", err, tt.wantErr)
			}

			if stderr.String() != wantPreview {
				t.Fatalf("stderr = %q, want %q", stderr.String(), wantPreview)
			}

			if !tt.confirmed {
				if stdout.Len() != 0 || len(removed) != 0 {
					t.Fatal(stdout.String(), removed)
				}

				return
			}

			if stdout.String() != bgTestUUID+"\n" || !slices.Equal(removed, []docker.BGContainer{row}) ||
				!slices.Equal(p.removeForces, []bool{false}) {
				t.Fatal(stdout.String(), removed, p.removeForces)
			}
		})
	}

	for _, stage := range []string{"table flush", "prompt"} {
		t.Run(stage+" write failure", func(t *testing.T) {
			p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: []docker.BGContainer{row}}
			var stdout bytes.Buffer
			stderr := bgPruneTestWriter(func(buf []byte) (int, error) {
				if stage == "table flush" || bytes.Contains(buf, []byte("[y/N]")) {
					return 0, io.ErrClosedPipe
				}

				return len(buf), nil
			})

			err := runBGPruneTest(t.Context(), t.TempDir(), p, unreadableBGPruneStdin(t), &stdout, stderr)
			removed := p.lifecycleActions
			if err == nil || !errors.Is(err, io.ErrClosedPipe) || len(removed) != 0 || stdout.Len() != 0 {
				t.Fatal(err, removed, stdout.String())
			}
		})
	}

	t.Run("cancel during confirmation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: []docker.BGContainer{row}}
		var stdout, stderr bytes.Buffer
		in := bgPruneTestReader(func(buf []byte) (int, error) {
			cancel()

			return copy(buf, "yes\n"), nil
		})

		err := runBGPruneTest(ctx, t.TempDir(), p, in, &stdout, &stderr)
		if !errors.Is(err, context.Canceled) || len(p.lifecycleActions) != 0 || stdout.Len() != 0 {
			t.Fatal(err, p.lifecycleActions, stdout.String())
		}
	})
}

func TestBGPruneConfirmationCancelFile(t *testing.T) {
	for _, tt := range []struct{ name, reply string }{
		{name: "idle pipe"},
		{name: "partial line", reply: "yes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in, reply, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			p := &bgCLIProbe{
				fakeDocker: newFakeDocker(0, false),
				rows:       []docker.BGContainer{{UUID: bgTestUUID, ID: "daemon-id", State: "exited"}},
			}
			prompted := make(chan struct{})
			stderr := bgPruneTestWriter(func(buf []byte) (int, error) {
				if bytes.Contains(buf, []byte("[y/N]")) {
					close(prompted)
				}

				return len(buf), nil
			})
			base := t.TempDir()
			var stdout bytes.Buffer
			var pruneErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				pruneErr = runBGPruneTest(ctx, base, p, in, &stdout, stderr)
			}()

			defer func() {
				// Release the read even when the cancellation assertion fails.
				_ = reply.Close()
				<-done
			}()

			select {
			case <-prompted:
			case <-done:
				t.Fatalf("prune exited before prompting: %v", pruneErr)
			case <-time.After(time.Second):
				t.Fatal("prune did not prompt")
			}

			if tt.reply != "" {
				if _, err := reply.WriteString(tt.reply); err != nil {
					t.Fatal(err)
				}

				waitBGPrunePartialRead(t, in)
			}

			cancel()

			select {
			case <-done:
				if !errors.Is(pruneErr, context.Canceled) || len(p.lifecycleActions) != 0 || stdout.Len() != 0 {
					t.Fatal(pruneErr, p.lifecycleActions, stdout.String())
				}
			case <-time.After(time.Second):
				t.Fatal("prune did not cancel while stdin remained open")
			}

			if _, err := in.Stat(); err != nil {
				t.Fatalf("prune did not leave stdin open: %v", err)
			}
		})
	}
}

func waitBGPrunePartialRead(t *testing.T, in *os.File) {
	t.Helper()
	conn, err := in.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}

	// Wait for the partial reply to be consumed so this exercises the second read.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var ready int
		var pollErr error
		err := conn.Control(func(fd uintptr) {
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			ready, pollErr = unix.Poll(fds, 0)
		})
		if err != nil {
			t.Fatal(err)
		}

		if pollErr == nil && ready == 0 {
			return
		}

		if pollErr != nil && pollErr != unix.EINTR {
			t.Fatal(pollErr)
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatal("prune did not read the partial reply")
}

func runBGPruneTest(
	ctx context.Context,
	baseDir string,
	p *bgCLIProbe,
	stdin io.Reader,
	stdout, stderr io.Writer,
	args ...string,
) error {
	cmd := newRootCmdWithDeps(baseDir, dockerDeps{api: p})
	cmd.SetArgs(append([]string{"bg", "prune"}, args...))
	cmd.SetIn(stdin)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)

	return cmd.ExecuteContext(ctx)
}

type bgPruneTestReader func([]byte) (int, error)

func (r bgPruneTestReader) Read(buf []byte) (int, error) {
	return r(buf)
}

type bgPruneTestWriter func([]byte) (int, error)

func (w bgPruneTestWriter) Write(buf []byte) (int, error) {
	return w(buf)
}

func unreadableBGPruneStdin(t *testing.T) io.Reader {
	t.Helper()

	return bgPruneTestReader(func([]byte) (int, error) {
		t.Error("prune read stdin unexpectedly")

		return 0, io.EOF
	})
}
