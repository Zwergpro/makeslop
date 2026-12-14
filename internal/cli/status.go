package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/Zwergpro/makeslop/internal/config"
	"github.com/Zwergpro/makeslop/internal/projectconfig"
	"github.com/Zwergpro/makeslop/internal/security"
	"github.com/Zwergpro/makeslop/internal/workspace"
)

type checkState string

const (
	checkOK   checkState = "ok"
	checkFail checkState = "fail"
	checkWarn checkState = "warn"
	checkInfo checkState = "info"
)

type checkList struct {
	checks []statusCheck
}

func (c *checkList) ready() bool {
	for _, ch := range c.checks {
		if ch.State == checkFail {
			return false
		}
	}
	return true
}

func (c *checkList) ok(name, detail string) {
	c.checks = append(c.checks, statusCheck{Name: name, State: checkOK, Detail: detail})
}

func (c *checkList) fail(name, detail string) {
	c.checks = append(c.checks, statusCheck{Name: name, State: checkFail, Detail: detail})
}

func (c *checkList) warn(name, detail string) {
	c.checks = append(c.checks, statusCheck{Name: name, State: checkWarn, Detail: detail})
}

func (c *checkList) info(name string) {
	c.checks = append(c.checks, statusCheck{Name: name, State: checkInfo})
}

var statusGlyphs = map[checkState]struct{ tty, plain string }{
	checkOK:   {"✓", "[ok]"},
	checkFail: {"✗", "[fail]"},
	checkWarn: {"!", "[!]"},
	checkInfo: {"–", "[–]"},
}

type statusCheck struct {
	Name   string     `json:"name"`
	State  checkState `json:"state"`
	Detail string     `json:"detail"`
}

type statusResult struct {
	Checks []statusCheck `json:"checks"`
	Ready  bool          `json:"ready"`
}

type isTTYFunc func(w io.Writer) bool

func defaultIsTTY(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func renderChecks(w io.Writer, checks []statusCheck, ready bool, tty bool) {
	// Rune-count widths so multi-byte Unicode glyphs align with ASCII bracket glyphs.
	glyphs := make([]string, len(checks))
	maxGlyph := 0
	maxName := 0
	for i, c := range checks {
		g := "?"
		if gl, ok := statusGlyphs[c.State]; ok {
			if tty {
				g = gl.tty
			} else {
				g = gl.plain
			}
		}
		glyphs[i] = g
		if gw := utf8.RuneCountInString(g); gw > maxGlyph {
			maxGlyph = gw
		}
		if nw := utf8.RuneCountInString(c.Name); nw > maxName {
			maxName = nw
		}
	}

	for i, c := range checks {
		if c.Detail != "" {
			fmt.Fprintf(w, "  %-*s  %-*s  %s\n", maxGlyph, glyphs[i], maxName, c.Name, c.Detail)
		} else {
			fmt.Fprintf(w, "  %-*s  %s\n", maxGlyph, glyphs[i], c.Name)
		}
	}

	fmt.Fprintln(w)
	if ready {
		fmt.Fprintln(w, "  ready")
	} else {
		// Preserve check order when choosing the next action.
		for _, c := range checks {
			if c.State == checkFail {
				fmt.Fprintf(w, "  not ready — %s\n", c.Detail)
				return
			}
		}
		fmt.Fprintln(w, "  not ready")
	}
}

func runStatus(
	cmd *cobra.Command,
	ws *workspace.Workspaces,
	baseDir, imageFlag string,
	jsonMode bool,
	ttyPred isTTYFunc,
	deps dockerDeps,
) error {
	ctx := cmd.Context()
	stderr := cmd.ErrOrStderr()

	cl := &checkList{}

	daemonUp := deps.checkDaemonPreflight(ctx) == nil
	if daemonUp {
		cl.ok("daemon", "")
	} else {
		cl.fail("daemon", "is docker running? — run 'docker info'")
	}

	// The image check needs to distinguish corrupt settings from an unset image.
	var loadedSettings *config.Settings
	var settingsUnreadable bool
	exists, err := config.BaseConfigExists(baseDir)
	if err != nil {
		settingsUnreadable = true
		cl.fail("base config", fmt.Sprintf("cannot read settings: %v", err))
	} else if !exists {
		cl.fail("base config", "run 'makeslop init' to create ~/.makeslop")
	} else {
		s, loadErr := config.Load(baseDir)
		if loadErr != nil {
			settingsUnreadable = true
			cl.fail("base config", fmt.Sprintf("corrupt settings: %v", loadErr))
		} else {
			loadedSettings = s
			cl.ok("base config", "")
		}
	}

	// Load the profile once for image, scan, and network without moving the workspace row.
	var (
		workspaceRoot string
		lookupErr     error
		pcfg          projectconfig.Config
		profileErr    error
	)

	pwd, pwdErr := resolvePwd()

	if pwdErr == nil {
		workspaceRoot, _, lookupErr = ws.Lookup(loadedSettings, pwd)
		if lookupErr == nil {
			path, err := selectedConfigPath(cmd, pwd)
			if err != nil {
				profileErr = err
			} else {
				pcfg, profileErr = loadMainConfig(workspaceRoot, path)
			}
		}
	}

	if profileErr != nil {
		// Launch does not inspect an image with an invalid profile. Report the error in scan and network.
		cl.info("image")
	} else {
		// An explicit image can be checked despite missing or corrupt settings.
		// Report configuration errors first; a down daemon would cost another timeout.
		var settingsImage string

		if loadedSettings != nil {
			settingsImage = loadedSettings.Image
		}

		imageName, resolveErr := resolveImage(imageFlag, pcfg.Image, settingsImage)

		switch {
		case !imageSet(imageFlag) && settingsUnreadable:
			cl.fail("image", "cannot check — settings unreadable")
		case resolveErr != nil:
			cl.fail("image", resolveErr.Error())
		case !daemonUp:
			cl.fail("image", "cannot check — daemon unreachable")

		default:
			imageFound, imageErr := deps.imageExistsPreflight(ctx, imageName)
			if imageErr != nil {
				cl.fail("image", fmt.Sprintf("error checking image %q: %v — is docker running?", imageName, imageErr))
			} else if !imageFound {
				cl.fail("image", imageNotFoundHint(imageName))
			} else {
				cl.ok("image", "")
			}
		}
	}

	switch {
	case pwdErr != nil:
		cl.fail("workspace", fmt.Sprintf("cannot resolve cwd: %v", pwdErr))

	case errors.Is(lookupErr, workspace.ErrNotRegistered):
		detail := fmt.Sprintf("not registered — run 'makeslop init' in %s", pwd)

		// Nil settings avoid repeating the parse error in the workspace row.
		if loadedSettings == nil {
			detail = "cannot check — settings unreadable"
		}

		cl.fail("workspace", detail)

	case lookupErr != nil:
		cl.fail("workspace", fmt.Sprintf("lookup error: %v", lookupErr))
	default:
		cl.ok("workspace", "")
	}

	switch {
	case workspaceRoot == "":
		cl.info("secret scan")
		cl.info("network")

	case profileErr != nil:
		name := projectconfig.Filename

		if flag := cmd.Flags().Lookup(configFlag); flag.Changed {
			name = flag.Value.String()

			if name == "" {
				name = "--config"
			}
		}

		cl.warn("secret scan", fmt.Sprintf("cannot read %s: %v", name, profileErr))
		cl.fail("network", fmt.Sprintf("cannot check — %s not loaded (see secret scan)", name))

	default:
		masked, _, scanErr := security.Scan(ctx, workspaceRoot, pcfg.Excludes.Patterns, pcfg.Excludes.SkipDirs)
		if scanErr != nil {
			cl.warn("secret scan", fmt.Sprintf("scan error: %v", scanErr))
		} else if len(masked) > 0 {
			cl.ok("secret scan", fmt.Sprintf("will mask %d file(s)", len(masked)))
		} else {
			cl.info("secret scan")
		}

		checkNetwork(ctx, cl, deps, daemonUp, pcfg.Network)
	}

	if jsonMode {
		result := statusResult{Checks: cl.checks, Ready: cl.ready()}
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if encErr := enc.Encode(result); encErr != nil {
			return fmt.Errorf("encode status JSON: %w", encErr)
		}
	} else {
		tty := ttyPred(stderr)
		renderChecks(stderr, cl.checks, cl.ready(), tty)
	}

	if !cl.ready() {
		return errSilent
	}

	return nil
}

// checkNetwork skips daemon inspection for unset and built-in modes.
func checkNetwork(ctx context.Context, cl *checkList, deps dockerDeps, daemonUp bool, n projectconfig.Network) {
	detail := n.Mode
	if len(n.Networks) > 0 {
		detail = "networks: " + strings.Join(n.Networks, ", ")
	}
	switch {
	case detail == "":
		cl.info("network")
	case !n.NeedsInspect():
		cl.ok("network", detail)
	case !daemonUp:
		cl.fail("network", "cannot check — daemon unreachable")
	default:
		if err := deps.networkPreflight(ctx, n); err != nil {
			cl.fail("network", err.Error())
		} else {
			cl.ok("network", detail)
		}
	}
}

func newStatusCmd(ws *workspace.Workspaces, baseDir string, ttyPred isTTYFunc, deps dockerDeps) *cobra.Command {
	var jsonMode bool
	var image string

	cmd := &cobra.Command{
		Use:          "status",
		Short:        "Report readiness: daemon, image, workspace, scan, network",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runStatus(cmd, ws, baseDir, image, jsonMode, ttyPred, deps)
		},
	}

	cmd.Flags().BoolVar(&jsonMode, "json", false,
		"emit JSON instead of human-readable output")
	cmd.Flags().StringVarP(&image, "image", "i", "",
		"container image to check (overrides project and settings images)")
	bindConfigFlag(cmd)

	return cmd
}
