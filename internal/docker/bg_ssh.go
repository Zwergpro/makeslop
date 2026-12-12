package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	moby "github.com/moby/moby/client"
)

const (
	sshdMissingExecutable = `exec: "sshd": executable file not found in $PATH`
	sshdPathHint          = "background image must have sshd on PATH"
	sshStartupStderrLimit = 4096
)

// sshStartupStderr retains only a prefix for startup diagnosis, including messages split across frames.
type sshStartupStderr struct {
	dst             io.Writer
	prefix          []byte
	endsWithNewline bool
}

func (w *sshStartupStderr) Write(p []byte) (int, error) {
	keep := min(len(p), sshStartupStderrLimit-len(w.prefix))
	w.prefix = append(w.prefix, p[:keep]...)

	n, err := w.dst.Write(p)
	if n > 0 {
		w.endsWithNewline = p[n-1] == '\n'
	}

	return n, err
}

// SSHProxyBG relays an SSH connection to sshd in the verified running sandbox named by target.
func (d *Docker) SSHProxyBG(ctx context.Context, target string, stdin io.Reader, stdout, stderr io.Writer) error {
	c, err := d.lookupBG(ctx, target)
	if err != nil {
		return err
	}

	if !c.running {
		return bgStateError(c)
	}

	if !sshSandboxUserConfigured(c.user) {
		return fmt.Errorf("background container %s must have a configured non-root user", c.UUID)
	}

	created, err := d.client.ExecCreate(ctx, c.ID, moby.ExecCreateOptions{
		Cmd:          []string{"sshd", "-i", "-e"},
		User:         c.user,
		WorkingDir:   c.Workdir,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return sshdExecError("create", c.UUID, err)
	}

	stream, err := d.client.ExecAttach(ctx, created.ID, moby.ExecAttachOptions{})
	if err != nil {
		return sshdExecError("attach", c.UUID, err)
	}

	startupStderr := sshStartupStderr{dst: stderr}
	err = relaySSH(ctx, &stream.HijackedResponse, stdin, stdout, &startupStderr)
	missing := bytes.Contains(startupStderr.prefix, []byte(sshdMissingExecutable))

	if err == nil {
		err = d.execExitStatus(ctx, c.UUID, created.ID)
	} else if !missing && strings.HasPrefix(err.Error(), "error from daemon in stream: ") {
		// stdcopy returns Docker system frames as errors instead of writing them to stderr.
		return sshdExecError("start", c.UUID, err)
	}

	if !missing {
		return err
	}

	if err == nil {
		return errors.New(sshdPathHint)
	}

	if _, ok := errors.AsType[*ExitError](err); !ok {
		return fmt.Errorf("%s: %w", sshdPathHint, err)
	}

	// The CLI maps ExitError to a status without printing it, so report the hint on its own stderr line.
	separator := ""
	if !startupStderr.endsWithNewline {
		separator = "\n"
	}

	if _, writeErr := fmt.Fprintf(stderr, "%smakeslop: %s\n", separator, sshdPathHint); writeErr != nil {
		return errors.Join(err, fmt.Errorf("write sshd diagnostic: %w", writeErr))
	}

	return err
}

func sshSandboxUserConfigured(configured string) bool {
	user, _, _ := strings.Cut(configured, ":")
	user = strings.TrimSpace(user)
	uid, err := strconv.ParseInt(user, 10, 64)
	rootUID := err == nil && uid == 0

	return user != "" && user != "root" && !rootUID
}

func sshdExecError(action, uuid string, cause error) error {
	err := fmt.Errorf("%s sshd in background container %s: %w", action, uuid, cause)
	if strings.Contains(cause.Error(), sshdMissingExecutable) {
		return fmt.Errorf("%s: %w", sshdPathHint, err)
	}

	return err
}
