package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
)

const testBGUUID = "018009ac-5fec-4c37-891a-244c91beda77"

const secondBGUUID = "118009ac-5fec-4c37-a91a-244c91beda77"

func bgLabels(uuid string) map[string]string {
	return map[string]string{
		"io.makeslop.bg.uuid":    uuid,
		"io.makeslop.bg.project": "demo",
		"io.makeslop.bg.shell":   "/bin/zsh",
	}
}

func bgInspection(uuid string, state container.ContainerState) moby.ContainerInspectResult {
	return moby.ContainerInspectResult{Container: container.InspectResponse{
		ID:    "daemon-id",
		Name:  "/makeslop-" + uuid,
		State: &container.State{Status: state, Running: state == "running"},
		Config: &container.Config{
			Labels:     bgLabels(uuid),
			Image:      "local:dev",
			User:       "1000",
			WorkingDir: "/workspace/demo",
		},
	}}
}

func bgNamedSummary(uuid, id, name string) container.Summary {
	labels := bgLabels(uuid)
	labels["io.makeslop.bg.name"] = name

	return container.Summary{
		ID:     id,
		Names:  []string{"/makeslop-" + uuid},
		Labels: labels,
		State:  "exited",
	}
}

type bgIdentityClient struct {
	noopClient
	inspected          string
	result             moby.ContainerInspectResult
	inspectErr         error
	inspectCalls       int
	inspectHasDeadline bool
	listOptions        moby.ContainerListOptions
	items              []container.Summary
	listErr            error
	listCalls          int
	listHasDeadline    bool
}

func (f *bgIdentityClient) ContainerInspect(
	ctx context.Context,
	name string,
	_ moby.ContainerInspectOptions,
) (moby.ContainerInspectResult, error) {
	f.inspected = name
	f.inspectCalls++
	_, f.inspectHasDeadline = ctx.Deadline()

	return f.result, f.inspectErr
}

func (f *bgIdentityClient) ContainerList(
	ctx context.Context,
	opts moby.ContainerListOptions,
) (moby.ContainerListResult, error) {
	f.listOptions = opts
	f.listCalls++
	_, f.listHasDeadline = ctx.Deadline()

	return moby.ContainerListResult{Items: f.items}, f.listErr
}

func TestBGIdentity(t *testing.T) {
	for _, uuid := range []string{
		"018009ac", "makeslop-" + testBGUUID, strings.ToUpper(testBGUUID), "garbage",
		strings.ReplaceAll(testBGUUID, "-", ""), "urn:uuid:" + testBGUUID, "{" + testBGUUID + "}",
		"018009ac-5fec-7c37-891a-244c91beda77", // not v4
		"018009ac-5fec-4c37-c91a-244c91beda77", // not RFC 9562 variant
	} {
		t.Run(uuid, func(t *testing.T) {
			f := &bgIdentityClient{result: bgInspection(testBGUUID, "running")}
			d := &Docker{client: f}

			if _, err := d.lookupBG(t.Context(), uuid); err == nil || f.inspected != "" {
				t.Fatalf("invalid handle inspected %q, err %v", f.inspected, err)
			}
		})
	}

	f := &bgIdentityClient{result: bgInspection(testBGUUID, "running")}
	d := &Docker{client: f}
	got, err := d.lookupBG(t.Context(), testBGUUID)
	if err != nil || got.ID != "daemon-id" || f.inspected != "makeslop-"+testBGUUID {
		t.Fatalf("lookup: %+v, %v, query %q", got, err, f.inspected)
	}

	if f.listCalls != 0 {
		t.Fatalf("direct UUID lookup listed %d times", f.listCalls)
	}

	f.result.Container.Name = "/renamed"

	if got, err := d.lookupBG(t.Context(), testBGUUID); err == nil || got.ID != "" {
		t.Fatalf("renamed container accepted: %+v, %v", got, err)
	}

	f.result = bgInspection(testBGUUID, "running")
	delete(f.result.Container.Config.Labels, "io.makeslop.bg.uuid")

	if got, err := d.lookupBG(t.Context(), testBGUUID); err == nil || got.ID != "" {
		t.Fatalf("unlabelled container accepted: %+v, %v", got, err)
	}

	failure := errors.New("daemon offline")
	f.inspectErr = failure

	if _, err := d.lookupBG(t.Context(), testBGUUID); !errors.Is(err, failure) {
		t.Fatalf("daemon error: %v", err)
	}

	f.inspectErr = errdefs.ErrNotFound.WithMessage("no such container: makeslop-" + testBGUUID)

	if _, err := d.lookupBG(t.Context(), testBGUUID); err == nil || strings.Contains(err.Error(), "makeslop-") {
		t.Fatalf("not-found error: %v", err)
	}
}

func TestBGName(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		want  bool
	}{
		{name: "letter", input: "a", want: true},
		{name: "digit", input: "9", want: true},
		{name: "internal hyphen", input: "api-2", want: true},
		{name: "60 letters", input: strings.Repeat("a", 60), want: true},
		{name: "empty", input: "", want: false},
		{name: "leading hyphen", input: "-a", want: false},
		{name: "trailing hyphen", input: "a-", want: false},
		{name: "uppercase", input: "A", want: false},
		{name: "underscore", input: "a_b", want: false},
		{name: "period", input: "a.b", want: false},
		{name: "non-ASCII", input: "café", want: false},
		{name: "61 letters", input: strings.Repeat("a", 61), want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if validBGName(tt.input) != tt.want {
				t.Fatal(tt.input)
			}
		})
	}

	for _, tt := range []struct{ name, id string }{
		{name: "v4", id: testBGUUID},
		{name: "v7", id: "018009ac-5fec-7c37-891a-244c91beda77"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			id := tt.id
			if validBGName(id) || validBGName(strings.ReplaceAll(id, "-", "")) {
				t.Fatal(id)
			}
		})
	}
}

func TestFindBGName(t *testing.T) {
	for _, tt := range []struct {
		name, target, wantID string
	}{
		{name: "missing returns zero row", target: "back", wantID: ""},
		{name: "match returns summary without inspection", target: "backend", wantID: "daemon-id"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &bgIdentityClient{items: []container.Summary{bgNamedSummary(testBGUUID, "daemon-id", "backend")}}
			d := &Docker{client: f}
			got, err := d.findBGName(t.Context(), tt.target)
			if err != nil || got.ID != tt.wantID {
				t.Fatal(got, err)
			}

			if tt.wantID == "" && got != (BGContainer{}) {
				t.Fatalf("expected a zero row, got %+v", got)
			}

			if f.inspectCalls != 0 {
				t.Fatalf("candidate discovery inspected %d times", f.inspectCalls)
			}
		})
	}
}

func TestLookupBGName(t *testing.T) {
	t.Run("stopped exact match", func(t *testing.T) {
		f := &bgIdentityClient{
			items: []container.Summary{
				bgNamedSummary(secondBGUUID, "other-id", "backend-2"),
				bgNamedSummary(testBGUUID, "daemon-id", "backend"),
			},
			result: bgInspection(testBGUUID, "exited"),
		}
		f.result.Container.Config.Labels["io.makeslop.bg.name"] = "backend"

		d := &Docker{client: f}
		got, err := d.lookupBG(t.Context(), "backend")
		if err != nil || got.UUID != testBGUUID || got.ID != "daemon-id" || !got.stopped {
			t.Fatal(got, err)
		}

		labels := f.listOptions.Filters["label"]
		exactFilter := len(f.listOptions.Filters) == 1 && len(labels) == 1 && labels["io.makeslop.bg.name=backend"]
		if f.listCalls != 1 || !f.listOptions.All || !exactFilter {
			t.Fatalf("list: %d calls, options %+v", f.listCalls, f.listOptions)
		}

		if f.inspectCalls != 1 || f.inspected != "makeslop-"+testBGUUID {
			t.Fatalf("inspect: %d calls, query %q", f.inspectCalls, f.inspected)
		}

		if got.Name != "backend" {
			t.Fatalf("inspected alias %q", got.Name)
		}

		if !f.listHasDeadline || !f.inspectHasDeadline {
			t.Fatalf("missing daemon deadline: list %t, inspect %t", f.listHasDeadline, f.inspectHasDeadline)
		}
	})

	daemonFailure := errors.New("daemon offline")

	for _, tt := range []struct {
		name         string
		change       func(*bgIdentityClient)
		wantInspects int
		wantErr      error
	}{
		{
			name: "missing",
			change: func(f *bgIdentityClient) {
				f.items[0].Labels["io.makeslop.bg.name"] = "backend-2"
			},
		},
		{
			name: "ambiguous",
			change: func(f *bgIdentityClient) {
				f.items = append(f.items, bgNamedSummary(secondBGUUID, "other-id", "backend"))
			},
		},
		{
			name: "invalid identity",
			change: func(f *bgIdentityClient) {
				f.items[0].Labels["io.makeslop.bg.uuid"] = secondBGUUID
			},
		},
		{
			name: "missing Docker ID",
			change: func(f *bgIdentityClient) {
				f.items[0].ID = ""
			},
		},
		{
			name: "changed ID",
			change: func(f *bgIdentityClient) {
				f.result.Container.ID = "other-id"
			},
			wantInspects: 1,
		},
		{
			name: "changed name",
			change: func(f *bgIdentityClient) {
				f.result.Container.Config.Labels["io.makeslop.bg.name"] = "backend-2"
			},
			wantInspects: 1,
		},
		{
			name: "changed UUID",
			change: func(f *bgIdentityClient) {
				f.result.Container.Name = "/makeslop-" + secondBGUUID
				f.result.Container.Config.Labels["io.makeslop.bg.uuid"] = secondBGUUID
			},
			wantInspects: 1,
		},
		{
			name: "list failure",
			change: func(f *bgIdentityClient) {
				f.listErr = daemonFailure
			},
			wantErr: daemonFailure,
		},
		{
			name: "inspect failure",
			change: func(f *bgIdentityClient) {
				f.inspectErr = daemonFailure
			},
			wantInspects: 1,
			wantErr:      daemonFailure,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &bgIdentityClient{
				items:  []container.Summary{bgNamedSummary(testBGUUID, "daemon-id", "backend")},
				result: bgInspection(testBGUUID, "exited"),
			}
			f.result.Container.Config.Labels["io.makeslop.bg.name"] = "backend"
			tt.change(f)

			d := &Docker{client: f}
			got, err := d.lookupBG(t.Context(), "backend")
			if err == nil || got.ID != "" {
				t.Fatal(got, err)
			}

			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("got error %v, want %v", err, tt.wantErr)
			}

			if f.listCalls != 1 || f.inspectCalls != tt.wantInspects {
				t.Fatalf("list: %d calls, inspect: %d calls", f.listCalls, f.inspectCalls)
			}
		})
	}
}

func TestListBG(t *testing.T) {
	named := bgNamedSummary(testBGUUID, "first", "backend")
	named.Created = 2

	f := &bgIdentityClient{items: []container.Summary{
		{
			ID:      "second",
			Names:   []string{"/makeslop-" + secondBGUUID},
			Labels:  bgLabels(secondBGUUID),
			Created: 2,
			State:   "running",
		},
		{ID: "lookalike", Names: []string{"/makeslop-" + testBGUUID}, Labels: bgLabels(secondBGUUID), Created: 3},
		{ID: "substring", Names: []string{"/prefix-makeslop-" + testBGUUID}, Labels: bgLabels(testBGUUID), Created: 4},
		named,
	}}

	d := &Docker{client: f}
	got, err := d.ListBG(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if !f.listOptions.All {
		t.Fatal("stopped containers not requested")
	}

	var ids []string

	for _, row := range got {
		ids = append(ids, row.ID)
	}

	if !slices.Equal(ids, []string{"first", "second"}) {
		t.Fatalf("listed %v", ids)
	}

	if got[0].State != "exited" || got[0].UUID != testBGUUID || got[0].Project != "demo" {
		t.Fatalf("stopped row %+v", got[0])
	}

	t.Run("named and legacy rows", func(t *testing.T) {
		if got[0].Name != "backend" || got[1].Name != "" {
			t.Fatal(got)
		}
	})
}
