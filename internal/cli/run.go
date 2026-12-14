package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Zwergpro/makeslop/internal/cache"
	"github.com/Zwergpro/makeslop/internal/config"
	"github.com/Zwergpro/makeslop/internal/docker"
	"github.com/Zwergpro/makeslop/internal/projectconfig"
	"github.com/Zwergpro/makeslop/internal/security"
	"github.com/Zwergpro/makeslop/internal/workspace"
)

func mergeUniqueSorted(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, s := range a {
		seen[s] = struct{}{}
	}
	for _, s := range b {
		seen[s] = struct{}{}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// resolveEnv decides the final -e order after host lookup. Missing host names
// are skipped; present values, including empty ones, pass through unchanged.
func resolveEnv(env projectconfig.Env, lookup func(string) (string, bool)) []string {
	out := make([]string, 0, len(env.Static)+len(env.Host))
	out = append(out, env.Static...)
	for _, name := range env.Host {
		if v, ok := lookup(name); ok {
			out = append(out, name+"="+v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	// projectconfig rejects duplicate keys, making an unstable sort safe.
	sort.Slice(out, func(i, j int) bool {
		ki, _, _ := strings.Cut(out[i], "=")
		kj, _, _ := strings.Cut(out[j], "=")
		return ki < kj
	})
	return out
}

// sandboxMountGates checks live paths before the pure BuildForeground call.
func sandboxMountGates(workspaceRoot string) (protect, maskHooks bool) {
	configPath := filepath.Join(workspaceRoot, projectconfig.Filename)
	if fi, err := os.Lstat(configPath); err == nil {
		// A missing bind source would fail container creation.
		protect = fi.Mode().IsRegular()
	}

	if fi, err := os.Lstat(filepath.Join(workspaceRoot, ".git")); err == nil {
		// Gitfile/worktree/submodule: .git is a regular file; real hooks dir is
		// outside workspace (documented residual risk) — only overlay on a dir.
		maskHooks = fi.IsDir()
	}
	return protect, maskHooks
}

// Symlink warnings bypass quietWriter because they signal incomplete masking.
func reportScanResults(stderr, chrome io.Writer, root string, join bool, masked, symlinkMatches []string) {
	prefix, in := "", ""
	if join {
		prefix, in = "join "+root+": ", " in "+root
	}
	if len(masked) > 0 {
		fmt.Fprintf(chrome, "makeslop: masked %d secret file(s)%s\n", len(masked), in)
	}
	for _, sym := range symlinkMatches {
		rel, relErr := filepath.Rel(root, sym)
		if relErr != nil {
			rel = sym
		}
		fmt.Fprintf(stderr,
			"makeslop: warning: %ssymlink %s matches a secret pattern but is NOT masked\n", prefix, rel)
	}
}

// Requiring a join's config again closes the gap between path validation and
// loading: removal cannot silently disable its masks.
func loadJoinedProject(ctx context.Context, stderr, chrome io.Writer, root string) (docker.Project, error) {
	pcfg, err := projectconfig.LoadExisting(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return docker.Project{}, errNotProject
		}

		return docker.Project{}, err
	}

	return scanProject(ctx, stderr, chrome, root, pcfg, true)
}

func scanProject(
	ctx context.Context,
	stderr, chrome io.Writer,
	root string,
	pcfg projectconfig.Config,
	join bool,
) (docker.Project, error) {
	prefix := ""
	if join {
		prefix = "join " + root + ": "
	}

	for _, w := range pcfg.Excludes.Warnings {
		fmt.Fprintf(stderr, "makeslop: warning: %s%s\n", prefix, w)
	}

	hasCache := len(pcfg.Cache.Shared)+len(pcfg.Cache.Local)+len(pcfg.Cache.Static) > 0
	hasEnv := len(pcfg.Env.Static)+len(pcfg.Env.Host) > 0
	hasNetwork := pcfg.Network.Mode != "" || len(pcfg.Network.Networks) > 0
	if join && (hasCache || hasEnv || hasNetwork) {
		fmt.Fprintf(chrome, "makeslop: %scache/environments/network settings ignored\n", prefix)
	}

	masked, symlinkMatches, err := security.Scan(ctx, root, pcfg.Excludes.Patterns, pcfg.Excludes.SkipDirs)
	if err != nil {
		return docker.Project{}, err
	}

	reportScanResults(stderr, chrome, root, join, masked, symlinkMatches)

	protect, maskHooks := sandboxMountGates(root)

	return docker.Project{
		MaskedFiles:   mergeUniqueSorted(masked, pcfg.Excludes.Files),
		MaskedDirs:    pcfg.Excludes.Dirs,
		ProtectConfig: protect,
		MaskGitHooks:  maskHooks,
	}, nil
}

type launchOptions struct {
	ImageFlag                string
	JoinFlags                []string
	OutOfHome, DryRun, Quiet bool
}

type preparedLaunch struct {
	Inputs docker.BuildInputs
	Cache  cache.Plan
}

func prepareLaunch(
	cmd *cobra.Command,
	ws *workspace.Workspaces,
	baseDir string,
	opts launchOptions,
	deps dockerDeps,
) (preparedLaunch, error) {
	chrome := &quietWriter{w: cmd.ErrOrStderr(), quiet: opts.Quiet}
	pwd, err := resolvePwd()
	if err != nil {
		return preparedLaunch{}, err
	}

	if err := ensureWithinHome(cmd.ErrOrStderr(), pwd, opts.OutOfHome); err != nil {
		return preparedLaunch{}, err
	}

	// Load once; pass the same *Settings to ws.Lookup to avoid a redundant read.
	s, err := config.Load(baseDir)
	if err != nil {
		return preparedLaunch{}, err
	}

	workspaceRoot, workspaceDir, lookupErr := ws.Lookup(s, pwd)

	var (
		configPath string
		pcfg       projectconfig.Config
		profileErr error
	)

	if lookupErr == nil {
		configPath, err = selectedConfigPath(cmd, pwd)
		if err != nil {
			return preparedLaunch{}, err
		}

		pcfg, profileErr = loadMainConfig(workspaceRoot, configPath)
	}

	// If unregistered, the empty project image preserves missing-image precedence.
	var image string
	if profileErr == nil {
		image, err = resolveImage(opts.ImageFlag, pcfg.Image, s.Image)
		if err != nil {
			return preparedLaunch{}, err
		}
	}

	if errors.Is(lookupErr, workspace.ErrNotRegistered) {
		fmt.Fprintf(cmd.ErrOrStderr(),
			"makeslop: no workspace registered for %s — run 'makeslop init' to register it\n",
			pwd)

		return preparedLaunch{}, errSilent
	}

	if lookupErr != nil {
		return preparedLaunch{}, lookupErr
	}

	mainName := filepath.Base(workspaceDir)

	// Check CLI joins before daemon preflight; their configs are loaded afterward.
	joins, err := resolveJoins(pwd, workspaceRoot, mainName, baseDir, opts.JoinFlags, opts.OutOfHome)
	if err != nil {
		return preparedLaunch{}, err
	}

	// Before the scan: a down daemon is reported immediately. Skipped on --dry-run.
	if !opts.DryRun {
		if daemonErr := deps.checkDaemonPreflight(cmd.Context()); daemonErr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(),
				"makeslop: %v — is docker running?\n", daemonErr)

			return preparedLaunch{}, errSilent
		}
	}

	// The image can come from the profile, but CLI join and daemon errors still take precedence over profile errors.
	if profileErr != nil {
		return preparedLaunch{}, profileErr
	}

	mainProj, err := scanProject(cmd.Context(), cmd.ErrOrStderr(), chrome, workspaceRoot, pcfg, false)
	if err != nil {
		return preparedLaunch{}, err
	}

	if len(pcfg.Join) > 0 {
		configuredJoins, err := resolveJoins(workspaceRoot, workspaceRoot, mainName, baseDir, pcfg.Join, opts.OutOfHome)
		if err != nil {
			return preparedLaunch{}, err
		}

		for _, cliJoin := range joins {
			if err, _ := checkJoinPeers(cliJoin, configuredJoins); err != nil {
				return preparedLaunch{}, err
			}
		}

		joins = append(configuredJoins, joins...)
	}

	mainProj.ProjectRoot = launchRoot(mainName, workspaceRoot)
	mainProj.AlternateConfig = alternateConfigPath(workspaceRoot, configPath)
	mainProj.Label = "project: " + workspaceRoot
	layout := docker.Layout{Main: mainProj}

	for _, j := range joins {
		p, err := loadJoinedProject(cmd.Context(), cmd.ErrOrStderr(), chrome, j.Host)
		if err != nil {
			return preparedLaunch{}, fmt.Errorf("join %s: %w", j.Host, err)
		}

		p.ProjectRoot = launchRoot(j.Name, j.Host)
		p.AlternateConfig = alternateConfigPath(j.Host, configPath)
		p.ReadOnly = j.ReadOnly
		p.Label = j.label()
		layout.Joins = append(layout.Joins, p)
	}

	plan, err := resolveProjectCache(baseDir, layout, pcfg)
	if err != nil {
		return preparedLaunch{}, err
	}

	inputs := docker.BuildInputs{
		CacheMounts: plan.Mounts(),
		Layout:      layout,
		Image:       image,
		Shell:       s.Shell,
		TmpDirSize:  s.TmpDirSize,
		Env:         resolveEnv(pcfg.Env, os.LookupEnv),
		Network:     pcfg.Network,
	}

	return preparedLaunch{Inputs: inputs, Cache: plan}, nil
}

func launchRoot(name, host string) docker.ProjectRoot {
	return docker.ProjectRoot{Name: name, HostRoot: host, ContainerRoot: path.Join("/workspace", name)}
}

func prepareLaunchExecution(cmd *cobra.Command, launch preparedLaunch, deps dockerDeps) error {
	image := launch.Inputs.Image
	imageFound, imageErr := deps.imageExistsPreflight(cmd.Context(), image)
	if imageErr != nil {
		fmt.Fprintf(cmd.ErrOrStderr(),
			"makeslop: check image %q: %v — is docker running?\n", image, imageErr)
		return errSilent
	}
	if !imageFound {
		fmt.Fprintln(cmd.ErrOrStderr(), "makeslop: "+imageNotFoundHint(image))
		return errSilent
	}

	if err := deps.networkPreflight(cmd.Context(), launch.Inputs.Network); err != nil {
		return err
	}

	return launch.Cache.Prepare(cmd.Context())
}

func runRun(cmd *cobra.Command, ws *workspace.Workspaces, baseDir string, opts launchOptions, deps dockerDeps) error {
	launch, err := prepareLaunch(cmd, ws, baseDir, opts, deps)
	if err != nil {
		return err
	}

	spec, err := docker.BuildForeground(launch.Inputs)
	if err != nil {
		return err
	}
	if opts.DryRun {
		fmt.Fprintln(cmd.OutOrStdout(), spec.ShellCommand())

		return nil
	}

	if err := prepareLaunchExecution(cmd, launch, deps); err != nil {
		return err
	}

	if err := deps.api.Run(cmd.Context(), spec); err != nil {
		if errors.Is(err, docker.ErrNoTTY) {
			fmt.Fprintln(cmd.ErrOrStderr(),
				"makeslop: stdin/stdout must be a TTY — run in an interactive terminal")
			return errSilent
		}
		return err
	}
	return nil
}

func newRunCmd(ws *workspace.Workspaces, baseDir string, deps dockerDeps) *cobra.Command {
	var opts launchOptions
	cmd := &cobra.Command{
		Use:          "run",
		Short:        "Launch the docker container for this workspace",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.Quiet, _ = cmd.Flags().GetBool("quiet")

			return runRun(cmd, ws, baseDir, opts, deps)
		},
	}
	bindLaunchFlags(cmd, &opts)

	return cmd
}

func bindLaunchFlags(cmd *cobra.Command, opts *launchOptions) {
	bindConfigFlag(cmd)
	cmd.Flags().BoolVarP(&opts.DryRun, "dry-run", "n", false,
		"print the docker run command instead of executing it")
	cmd.Flags().BoolVar(&opts.OutOfHome, "out-of-home", false,
		"allow running outside the user's home directory")
	cmd.Flags().StringVarP(&opts.ImageFlag, "image", "i", "",
		"container image to run (overrides project and settings images)")
	cmd.Flags().StringArrayVarP(&opts.JoinFlags, "join", "j", nil,
		"mount another makeslop project at /workspace/<basename>; `path[:ro|:rw]`, repeatable (default rw)")
}
