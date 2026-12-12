package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
)

func TestBGSpec(t *testing.T) {
	in := modeInputs()
	in.Shell = "/bin/a shell"
	in.Env = []string{"X=ok", "ZMX_DIR=/tmp/user-controlled"}
	in.Network.Networks = []string{"one", "two"}
	in.Layout.Main.MaskedDirs = []string{"/host/demo/private"}
	fg := testForegroundCreate(in)
	spec, err := BuildBackground(in, testBGUUID, "")
	if err != nil {
		t.Fatal(err)
	}
	bg := spec.create
	if !fg.HostConfig().AutoRemove || bg.HostConfig().AutoRemove {
		t.Fatal("foreground/background auto-remove mismatch")
	}

	cfg := bg.ContainerConfig()
	want := []string{"zmx", "attach", "agent", "/bin/a shell"}
	if !slices.Equal(cfg.Cmd, want) || cfg.Entrypoint != nil || !cfg.OpenStdin || !cfg.Tty {
		t.Fatalf("bg config: %+v", cfg)
	}

	if cfg.Labels["io.makeslop.bg.shell"] != "/bin/a shell" {
		t.Fatal("original shell not stored")
	}

	privateSocket := strings.Count(strings.Join(cfg.Env, "\n"), "ZMX_DIR=") == 1 &&
		slices.Contains(cfg.Env, "ZMX_DIR=/tmp/makeslop-zmx")
	if !privateSocket || !slices.Contains(cfg.Env, "X=ok") || fg.Env[1] != "ZMX_DIR=/tmp/user-controlled" {
		t.Fatalf("bg/fg env: %v / %v", cfg.Env, fg.Env)
	}

	argv := bg.Args()
	detached := !slices.Contains(argv, "--rm") && slices.Contains(argv, "-dit")
	if !slices.Equal(argv[len(argv)-4:], want) || !detached || !slices.Contains(argv, "makeslop-"+testBGUUID) {
		t.Fatalf("bg argv: %v", argv)
	}

	dry := bg.ShellCommand()
	if !strings.HasSuffix(dry, "  '/bin/a shell'") || strings.Contains(dry, "user-controlled") {
		t.Fatalf("dry run: %s", dry)
	}

	hc := bg.HostConfig()
	hc.AutoRemove = true

	if !reflect.DeepEqual(hc, fg.HostConfig()) || !reflect.DeepEqual(bg.NetworkingConfig(), fg.NetworkingConfig()) {
		t.Fatal("background changed launch policy")
	}
}

type bgLifecycleClient struct {
	bgIdentityClient
	calls           []string
	mutations       []string
	createOptions   moby.ContainerCreateOptions
	mutationID      string
	removed         string
	stopOptions     []moby.ContainerStopOptions
	stopBounded     bool
	removeOptions   moby.ContainerRemoveOptions
	cleanupCtxErr   error
	cleanupErr      error
	startErr        error
	startBounded    bool
	lookupBounded   bool
	probeStarted    bool
	onCreate        func()
	probeExitCode   int
	probeInspectErr error
	probeStartErr   error
	probeErr        error
	probeOptions    moby.ExecCreateOptions
}

func (f *bgLifecycleClient) ContainerCreate(
	_ context.Context,
	opts moby.ContainerCreateOptions,
) (moby.ContainerCreateResult, error) {
	const id = "new-id"

	f.calls = append(f.calls, "create")
	f.mutations = append(f.mutations, "create:"+id)
	f.createOptions = opts

	if f.onCreate != nil {
		f.onCreate()
	}

	return moby.ContainerCreateResult{ID: id}, nil
}

func (f *bgLifecycleClient) ContainerInspect(
	ctx context.Context,
	id string,
	_ moby.ContainerInspectOptions,
) (moby.ContainerInspectResult, error) {
	f.calls = append(f.calls, "inspect")
	f.inspected = id

	if id == bgPrefix+testBGUUID {
		_, f.lookupBounded = ctx.Deadline()
	}

	return f.result, f.inspectErr
}

func (f *bgLifecycleClient) ContainerStart(
	ctx context.Context,
	id string,
	_ moby.ContainerStartOptions,
) (moby.ContainerStartResult, error) {
	f.calls = append(f.calls, "start")
	f.mutations = append(f.mutations, "start:"+id)
	f.mutationID = id
	_, f.startBounded = ctx.Deadline()

	if ctx.Err() != nil {
		return moby.ContainerStartResult{}, ctx.Err()
	}

	if f.startErr == nil {
		f.result = bgInspection(testBGUUID, "running")
	}

	return moby.ContainerStartResult{}, f.startErr
}

func (f *bgLifecycleClient) ContainerStop(
	ctx context.Context,
	id string,
	opts moby.ContainerStopOptions,
) (moby.ContainerStopResult, error) {
	f.calls = append(f.calls, "stop")
	f.mutations = append(f.mutations, "stop:"+id)
	f.stopOptions = append(f.stopOptions, opts)
	_, f.stopBounded = ctx.Deadline()
	f.mutationID = id
	f.result = bgInspection(testBGUUID, "exited")

	return moby.ContainerStopResult{}, nil
}

func (f *bgLifecycleClient) ContainerRemove(
	ctx context.Context,
	id string,
	opts moby.ContainerRemoveOptions,
) (moby.ContainerRemoveResult, error) {
	f.calls = append(f.calls, "remove")
	f.mutations = append(f.mutations, "remove:"+id)
	f.removed = id
	f.removeOptions = opts
	f.cleanupCtxErr = ctx.Err()

	if f.cleanupErr == nil {
		f.items = slices.DeleteFunc(f.items, func(item container.Summary) bool { return item.ID == id })
	}

	return moby.ContainerRemoveResult{}, f.cleanupErr
}

func (f *bgLifecycleClient) ExecCreate(
	_ context.Context,
	_ string,
	opts moby.ExecCreateOptions,
) (moby.ExecCreateResult, error) {
	f.calls = append(f.calls, "probe")
	f.probeOptions = opts

	return moby.ExecCreateResult{ID: "probe-id"}, f.probeErr
}

func (f *bgLifecycleClient) ExecInspect(
	_ context.Context,
	_ string,
	_ moby.ExecInspectOptions,
) (moby.ExecInspectResult, error) {
	return moby.ExecInspectResult{ExitCode: f.probeExitCode}, f.probeInspectErr
}

func (f *bgLifecycleClient) ExecStart(
	_ context.Context,
	id string,
	opts moby.ExecStartOptions,
) (moby.ExecStartResult, error) {
	f.probeStarted = opts.Detach && id == "probe-id"

	return moby.ExecStartResult{}, f.probeStartErr
}

func TestBGStartProbeError(t *testing.T) {
	cause := errors.New("daemon unavailable")
	for name, f := range map[string]*bgLifecycleClient{
		"create": {probeErr: cause}, "start": {probeStartErr: cause}, "inspect": {probeInspectErr: cause},
	} {
		t.Run(name, func(t *testing.T) {
			f.result = bgInspection(testBGUUID, "running")
			saved := BGContainer{UUID: testBGUUID, ID: "daemon-id", Project: "demo"}
			err := (&Docker{client: f}).StartBG(t.Context(), saved)
			if !errors.Is(err, cause) || strings.Contains(err.Error(), "restart") {
				t.Fatalf("probe failure: %v", err)
			}
		})
	}
}

func TestBGProbeStalledResponse(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/daemon-id/exec"):
			_, _ = w.Write([]byte(`{"Id":"probe-id"}`))
		case strings.HasSuffix(r.URL.Path, "/exec/probe-id/start"):
			close(started)

			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer close(release)
	cli, err := moby.New(moby.WithHost("tcp://"+srv.Listener.Addr().String()), moby.WithAPIVersion("1.48"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := cli.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := (&Docker{client: cli}).bgSessionReady(ctx, "daemon-id"); done <- err }()

	select {
	case <-started:
	case err := <-done:
		t.Fatalf("probe did not start: %v", err)
	case <-time.After(time.Second):
		t.Fatal("probe did not reach daemon")
	}

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("probe error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("stalled response ignored cancellation")
	}
}

func TestBGLifecycle(t *testing.T) {
	stop := func(d *Docker, ctx context.Context, c BGContainer) error {
		return d.StopBG(ctx, c, BGStopOptions{})
	}
	restart := func(d *Docker, ctx context.Context, c BGContainer) error {
		return d.RestartBG(ctx, c, BGStopOptions{})
	}
	remove := func(d *Docker, ctx context.Context, c BGContainer) error {
		return d.RemoveBG(ctx, c, false)
	}

	for _, tt := range []struct {
		name          string
		state         container.ContainerState
		action        func(*Docker, context.Context, BGContainer) error
		calls         []string
		wantErr       string
		probeExitCode int
	}{
		{"stop running", "running", stop, []string{"inspect", "stop"}, "", 0},
		{"stop stopped", "exited", stop, []string{"inspect"}, "", 0},
		{"start ready", "running", (*Docker).StartBG, []string{"inspect", "probe"}, "", 0},
		{"start running unready", "running", (*Docker).StartBG, []string{"inspect", "probe"}, "bg restart", 1},
		{"probe could not execute", "running", (*Docker).StartBG, []string{"inspect", "probe"}, "status 126", 126},
		{"start stopped", "exited", (*Docker).StartBG, []string{"inspect", "start", "inspect", "probe"}, "", 0},
		{
			name:   "restart running",
			state:  "running",
			action: restart,
			calls:  []string{"inspect", "stop", "start", "inspect", "probe"},
		},
		{"restart stopped", "exited", restart, []string{"inspect", "start", "inspect", "probe"}, "", 0},
		{"remove stopped", "exited", remove, []string{"inspect", "remove"}, "", 0},
		{"remove running", "running", remove, []string{"inspect"}, "bg stop", 0},
		{"remove paused", "paused", remove, []string{"inspect"}, "paused", 0},
		{"start restarting", "restarting", (*Docker).StartBG, []string{"inspect"}, "restarting", 0},
		{"stop removing", "removing", stop, []string{"inspect"}, "removing", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &bgLifecycleClient{
				bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, tt.state)},
				probeExitCode:    tt.probeExitCode,
			}
			d := &Docker{client: f}
			saved := BGContainer{UUID: testBGUUID, ID: "daemon-id", Project: "demo", State: "exited", stopped: true}
			err := tt.action(d, t.Context(), saved)
			unexpectedError := tt.wantErr == "" && err != nil
			missingError := tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr))
			if unexpectedError || missingError {
				t.Fatalf("error %v, want %q", err, tt.wantErr)
			}

			if !f.lookupBounded {
				t.Error("identity lookup has no deadline")
			}

			if !slices.Equal(f.calls, tt.calls) {
				t.Fatalf("calls %v, want %v", f.calls, tt.calls)
			}

			wrongTarget := f.mutationID != "" && f.mutationID != "daemon-id"
			unsafeRemoval := f.removed != "" &&
				(f.removed != "daemon-id" || f.removeOptions != (moby.ContainerRemoveOptions{}))
			if wrongTarget || unsafeRemoval {
				t.Fatal("wrong lifecycle mutation")
			}
		})
	}
}

func TestBGPruneRace(t *testing.T) {
	f := &bgLifecycleClient{bgIdentityClient: bgIdentityClient{
		items:  []container.Summary{bgNamedSummary(testBGUUID, "daemon-id", "backend")},
		result: bgInspection(testBGUUID, "running"),
	}}
	d := &Docker{client: f}
	rows, err := d.ListBG(t.Context())
	if err != nil || len(rows) != 1 || rows[0].State != "exited" {
		t.Fatal(err, rows)
	}

	err = d.RemoveBG(t.Context(), rows[0], false)
	if err == nil || f.removed != "" {
		t.Fatal(err, f.removed)
	}

	if !strings.Contains(err.Error(), "running") || f.listCalls != 1 || f.inspected != bgPrefix+testBGUUID {
		t.Fatal(err, f.listCalls, f.inspected)
	}
}

func TestBGLifecycleOptions(t *testing.T) {
	saved := BGContainer{UUID: testBGUUID, ID: "daemon-id", Project: "demo"}
	indefinite, immediate, grace := -1, 0, 5

	for _, verb := range []struct {
		name   string
		action func(*Docker, context.Context, BGContainer, BGStopOptions) error
	}{
		{"stop", (*Docker).StopBG},
		{"restart", (*Docker).RestartBG},
	} {
		for _, tt := range []struct {
			name string
			opts BGStopOptions
			want moby.ContainerStopOptions
		}{
			{"omitted", BGStopOptions{}, moby.ContainerStopOptions{}},
			{"indefinite", BGStopOptions{Timeout: &indefinite}, moby.ContainerStopOptions{Timeout: &indefinite}},
			{"immediate", BGStopOptions{Timeout: &immediate}, moby.ContainerStopOptions{Timeout: &immediate}},
			{"signal", BGStopOptions{Signal: "SIGINT"}, moby.ContainerStopOptions{Signal: "SIGINT"}},
			{
				"grace and signal",
				BGStopOptions{Timeout: &grace, Signal: "SIGINT"},
				moby.ContainerStopOptions{Timeout: &grace, Signal: "SIGINT"},
			},
		} {
			t.Run(verb.name+"/"+tt.name, func(t *testing.T) {
				f := &bgLifecycleClient{bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")}}
				if err := verb.action(&Docker{client: f}, t.Context(), saved, tt.opts); err != nil {
					t.Fatal(err)
				}

				got, want := f.stopOptions, []moby.ContainerStopOptions{tt.want}
				if !reflect.DeepEqual(got, want) || f.stopBounded {
					t.Fatalf("stop options %+v, want %+v; deadline %v", got, want, f.stopBounded)
				}
			})
		}
	}

	t.Run("restart stopped without stopping", func(t *testing.T) {
		f := &bgLifecycleClient{bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "exited")}}
		err := (&Docker{client: f}).RestartBG(t.Context(), saved, BGStopOptions{Signal: "SIGINT"})
		if err != nil || len(f.stopOptions) != 0 || !slices.Equal(f.mutations, []string{"start:daemon-id"}) {
			t.Fatal(err, f.stopOptions, f.mutations)
		}
	})

	for _, tt := range []struct {
		name  string
		state container.ContainerState
		force bool
	}{
		{"remove stopped", "exited", false},
		{"force remove stopped", "exited", true},
		{"force remove running", "running", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &bgLifecycleClient{bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, tt.state)}}
			err := (&Docker{client: f}).RemoveBG(t.Context(), saved, tt.force)
			want := moby.ContainerRemoveOptions{Force: tt.force}

			if err != nil || f.removed != "daemon-id" || !reflect.DeepEqual(f.removeOptions, want) {
				t.Fatalf("removed %q with options %+v, want %+v; error %v", f.removed, f.removeOptions, want, err)
			}
		})
	}

	for _, state := range []container.ContainerState{"paused", "restarting", "removing", "unknown"} {
		t.Run("force rejects "+string(state), func(t *testing.T) {
			f := &bgLifecycleClient{bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, state)}}
			err := (&Docker{client: f}).RemoveBG(t.Context(), saved, true)
			if err == nil || !strings.Contains(err.Error(), string(state)) || len(f.mutations) != 0 {
				t.Fatal(err, f.mutations)
			}
		})
	}
}

func TestBGLifecycleRecheck(t *testing.T) {
	actions := map[string]func(*Docker, context.Context, BGContainer) error{
		"start": (*Docker).StartBG,
		"stop": func(d *Docker, ctx context.Context, c BGContainer) error {
			return d.StopBG(ctx, c, BGStopOptions{})
		},
		"restart": func(d *Docker, ctx context.Context, c BGContainer) error {
			return d.RestartBG(ctx, c, BGStopOptions{})
		},
		"remove": func(d *Docker, ctx context.Context, c BGContainer) error {
			return d.RemoveBG(ctx, c, true)
		},
	}

	for _, tt := range []struct {
		name        string
		change      func(*bgLifecycleClient, *BGContainer)
		wantInspect bool
	}{
		{"missing", func(f *bgLifecycleClient, _ *BGContainer) { f.inspectErr = errdefs.ErrNotFound }, true},
		{"foreign", func(f *bgLifecycleClient, _ *BGContainer) { f.result.Container.Config.Labels = nil }, true},
		{"changed ID", func(f *bgLifecycleClient, _ *BGContainer) { f.result.Container.ID = "other-id" }, true},
		{
			name: "changed project",
			change: func(f *bgLifecycleClient, _ *BGContainer) {
				f.result.Container.Config.Labels[bgProjectLabel] = "other-project"
			},
			wantInspect: true,
		},
		{"empty saved ID", func(_ *bgLifecycleClient, c *BGContainer) { c.ID = "" }, false},
		{"invalid saved UUID", func(_ *bgLifecycleClient, c *BGContainer) { c.UUID = "backend" }, false},
	} {
		for verb, action := range actions {
			t.Run(tt.name+"/"+verb, func(t *testing.T) {
				saved := BGContainer{UUID: testBGUUID, ID: "daemon-id", Project: "demo"}
				f := &bgLifecycleClient{bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")}}
				tt.change(f, &saved)

				err := action(&Docker{client: f}, t.Context(), saved)
				if err == nil || len(f.mutations) != 0 {
					t.Fatal(err, f.mutations)
				}

				wantInspect := ""
				if tt.wantInspect {
					wantInspect = bgPrefix + testBGUUID
				}

				if f.inspected != wantInspect || f.listCalls != 0 {
					t.Fatalf("inspected %q, want %q; listed %d times", f.inspected, wantInspect, f.listCalls)
				}
			})
		}
	}
}

func TestBGRestartStartFailureKeepsContainer(t *testing.T) {
	f := &bgLifecycleClient{
		bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
		startErr:         context.DeadlineExceeded,
	}
	d := &Docker{client: f}
	saved := BGContainer{UUID: testBGUUID, ID: "daemon-id", Project: "demo"}
	err := d.RestartBG(t.Context(), saved, BGStopOptions{})
	if !f.startBounded || !errors.Is(err, context.DeadlineExceeded) || f.removed != "" {
		t.Fatalf("restart: deadline=%v, removed=%q, err=%v", f.startBounded, f.removed, err)
	}
}

func TestBGRun(t *testing.T) {
	for _, name := range []string{"success", "cancelled", "cleanup failed", "missing zmx"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &bgLifecycleClient{}
			d := &Docker{client: f}

			if name == "cancelled" || name == "cleanup failed" {
				f.onCreate = cancel
			}

			if name == "cleanup failed" {
				f.cleanupErr = errors.New("not removed")
			}

			if name == "missing zmx" {
				f.startErr = errors.New("zmx: executable file not found")
			}

			in := modeInputs()
			in.Shell = "/bin/zsh"
			spec, err := BuildBackground(in, testBGUUID, "")
			if err != nil {
				t.Fatal(err)
			}
			err = d.RunBG(ctx, spec)

			if f.listCalls != 0 {
				t.Fatalf("unnamed launch listed %d times", f.listCalls)
			}

			if f.createOptions.Name != "makeslop-"+testBGUUID || f.mutationID != "new-id" {
				t.Fatalf("create/start: %+v, %q", f.createOptions, f.mutationID)
			}

			if name == "success" {
				got := f.createOptions
				if !reflect.DeepEqual(got, spec.create.createOptions()) {
					t.Fatalf("runner create differs from planned options: %+v", got)
				}

				wantCalls := []string{"create", "start", "inspect", "probe"}
				if err != nil || f.removed != "" || !slices.Equal(f.calls, wantCalls) {
					t.Fatalf("success: %v, %v", f.calls, err)
				}

				queriedSession := f.probeStarted && slices.Equal(f.probeOptions.Cmd, []string{"zmx", "get", "agent"})
				if !queriedSession || !slices.Contains(f.probeOptions.Env, "ZMX_DIR=/tmp/makeslop-zmx") {
					t.Fatalf("probe %+v", f.probeOptions)
				}
			} else if err == nil || f.removed != "new-id" || !f.removeOptions.Force || f.cleanupCtxErr != nil {
				t.Fatalf("cleanup: %v, %v", f.calls, err)
			}

			if name == "cleanup failed" && !strings.Contains(err.Error(), testBGUUID) {
				t.Fatalf("recovery UUID missing: %v", err)
			}
		})
	}
}

func TestBGRunName(t *testing.T) {
	spec, err := BuildBackground(modeInputs(), testBGUUID, "backend")
	if err != nil {
		t.Fatal(err)
	}

	running := bgNamedSummary(secondBGUUID, "daemon-id", "backend")
	running.State = "running"
	stopped := bgNamedSummary(secondBGUUID, "daemon-id", "backend")
	created := bgNamedSummary(testBGUUID, "new-id", "backend")
	listFailure := errors.New("daemon offline")

	for _, tt := range []struct {
		name          string
		before        []container.Summary
		after         []container.Summary
		beforeErr     error
		afterErr      error
		wantLists     int
		wantMutations []string
		wantCleanup   bool
	}{
		{name: "running owner", before: []container.Summary{running}, wantLists: 1},
		{name: "stopped owner", before: []container.Summary{stopped}, wantLists: 1},
		{name: "initial list error", beforeErr: listFailure, wantLists: 1},
		{
			name:          "duplicate owners",
			after:         []container.Summary{created, stopped},
			wantLists:     2,
			wantMutations: []string{"create:new-id", "remove:new-id"},
			wantCleanup:   true,
		},
		{
			name:          "missing new row",
			wantLists:     2,
			wantMutations: []string{"create:new-id", "remove:new-id"},
			wantCleanup:   true,
		},
		{
			name:          "wrong Docker ID",
			after:         []container.Summary{bgNamedSummary(testBGUUID, "daemon-id", "backend")},
			wantLists:     2,
			wantMutations: []string{"create:new-id", "remove:new-id"},
			wantCleanup:   true,
		},
		{
			name:          "wrong UUID",
			after:         []container.Summary{bgNamedSummary(secondBGUUID, "new-id", "backend")},
			wantLists:     2,
			wantMutations: []string{"create:new-id", "remove:new-id"},
			wantCleanup:   true,
		},
		{
			name:          "list error after create",
			afterErr:      listFailure,
			wantLists:     2,
			wantMutations: []string{"create:new-id", "remove:new-id"},
			wantCleanup:   true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &bgLifecycleClient{bgIdentityClient: bgIdentityClient{items: tt.before, listErr: tt.beforeErr}}
			f.onCreate = func() {
				f.items = tt.after
				f.listErr = tt.afterErr
			}

			err := (&Docker{client: f}).RunBG(t.Context(), spec)
			if err == nil || f.listCalls != tt.wantLists || !slices.Equal(f.mutations, tt.wantMutations) {
				t.Fatalf("err=%v, lists=%d, mutations=%v, calls=%v", err, f.listCalls, f.mutations, f.calls)
			}

			if slices.Contains(f.calls, "start") || f.removeOptions.Force != tt.wantCleanup {
				t.Fatal(f.calls, f.removeOptions.Force)
			}

			if slices.Contains(f.calls, "inspect") || !strings.Contains(err.Error(), "backend") {
				t.Fatal(err, f.calls)
			}

			if (tt.beforeErr != nil || tt.afterErr != nil) && !errors.Is(err, listFailure) {
				t.Fatalf("list error not propagated: %v", err)
			}
		})
	}
}

func TestBGRunNameReuse(t *testing.T) {
	ctx := t.Context()
	f := &bgLifecycleClient{bgIdentityClient: bgIdentityClient{
		items:  []container.Summary{bgNamedSummary(secondBGUUID, "daemon-id", "backend")},
		result: bgInspection(secondBGUUID, "exited"),
	}}
	f.result.Container.Config.Labels[bgNameLabel] = "backend"
	d := &Docker{client: f}

	saved, err := d.ResolveBG(ctx, "backend")
	if err != nil {
		t.Fatal(err)
	}

	if err := d.RemoveBG(ctx, saved, false); err != nil {
		t.Fatal(err)
	}

	if f.removed != "daemon-id" || f.removeOptions != (moby.ContainerRemoveOptions{}) || len(f.items) != 0 {
		t.Fatal(f.removed, f.removeOptions, f.items)
	}

	spec, err := BuildBackground(modeInputs(), testBGUUID, "backend")
	if err != nil {
		t.Fatal(err)
	}

	f.onCreate = func() {
		f.items = append(f.items, bgNamedSummary(testBGUUID, "new-id", "backend"))
	}

	if err := d.RunBG(ctx, spec); err != nil {
		t.Fatal(err)
	}

	want := []string{"remove:daemon-id", "create:new-id", "start:new-id"}
	if !slices.Equal(f.mutations, want) || f.listCalls != 3 {
		t.Fatal(f.mutations, f.listCalls)
	}
}
