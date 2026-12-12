package docker

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"uuid"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
)

const (
	bgPrefix       = "makeslop-"
	bgUUIDLabel    = "io.makeslop.bg.uuid"
	bgNameLabel    = "io.makeslop.bg.name"
	bgProjectLabel = "io.makeslop.bg.project"
	bgShellLabel   = "io.makeslop.bg.shell"
)

func validBGUUID(s string) bool {
	u, err := uuid.Parse(s)
	if err != nil {
		return false
	}

	// Parse accepts alternate spellings; Docker names use only canonical v4 UUIDs.
	isV4 := u[6]>>4 == 4 && u[8]>>6 == 0b10

	return isV4 && s == u.String()
}

var bgNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,58}[a-z0-9])?$`)

func validBGName(name string) bool {
	if !bgNamePattern.MatchString(name) {
		return false
	}

	_, err := uuid.Parse(name)

	return err != nil
}

// BGContainer describes a background container discovered on the selected daemon.
// ID is the internal daemon ID, not the public UUID used by the CLI.
type BGContainer struct {
	UUID, ID, Name, Project, State, Image, Shell, Workdir string
	Created                                               int64
	user                                                  string
	running                                               bool
	stopped                                               bool
}

func bgIdentity(name string, labels map[string]string) (string, bool) {
	uuid, ok := strings.CutPrefix(strings.TrimPrefix(name, "/"), bgPrefix)

	return uuid, ok && validBGUUID(uuid) && labels[bgUUIDLabel] == uuid
}

func bgSummary(item container.Summary) BGContainer {
	for _, name := range item.Names {
		if uuid, ok := bgIdentity(name, item.Labels); ok {
			return BGContainer{
				UUID:    uuid,
				ID:      item.ID,
				Name:    item.Labels[bgNameLabel],
				Project: item.Labels[bgProjectLabel],
				Image:   item.Image,
				State:   string(item.State),
				Created: item.Created,
			}
		}
	}

	return BGContainer{}
}

// findBGName discovers candidates only; an action requires a verified inspection.
func (d *Docker) findBGName(ctx context.Context, name string) (BGContainer, error) {
	listCtx, cancel := WithPreflightTimeout(ctx)
	defer cancel()

	reply, err := d.client.ContainerList(
		listCtx,
		moby.ContainerListOptions{All: true, Filters: moby.Filters{}.Add("label", bgNameLabel+"="+name)},
	)
	if err != nil {
		return BGContainer{}, fmt.Errorf("list background containers named %q: %w", name, err)
	}

	var match BGContainer

	for _, item := range reply.Items {
		if item.Labels[bgNameLabel] != name {
			continue
		}

		row := bgSummary(item)
		if row.ID == "" {
			return BGContainer{}, fmt.Errorf("invalid container identity for background name %q", name)
		}

		if match.ID != "" {
			return BGContainer{}, fmt.Errorf("background name %q is ambiguous", name)
		}

		match = row
	}

	return match, nil
}

// ListBG returns managed containers in newest-first order, including stopped ones.
func (d *Docker) ListBG(ctx context.Context) ([]BGContainer, error) {
	listCtx, cancel := WithPreflightTimeout(ctx)
	defer cancel()

	reply, err := d.client.ContainerList(
		listCtx,
		moby.ContainerListOptions{All: true, Filters: moby.Filters{}.Add("name", "^/"+bgPrefix)},
	)
	if err != nil {
		return nil, fmt.Errorf("list background containers: %w", err)
	}

	var rows []BGContainer

	for _, item := range reply.Items {
		if row := bgSummary(item); row.UUID != "" {
			rows = append(rows, row)
		}
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Created == rows[j].Created {
			return rows[i].UUID < rows[j].UUID
		}

		return rows[i].Created > rows[j].Created
	})

	return rows, nil
}

// ResolveBG verifies the container identified by an exact alias or full UUID.
func (d *Docker) ResolveBG(ctx context.Context, target string) (BGContainer, error) {
	return d.lookupBG(ctx, target)
}

func (d *Docker) recheckBG(ctx context.Context, saved BGContainer) (BGContainer, error) {
	if saved.ID == "" || !validBGUUID(saved.UUID) {
		return BGContainer{}, fmt.Errorf("invalid saved background container identity")
	}

	row, err := d.inspectBG(ctx, saved.UUID)
	if err != nil {
		return BGContainer{}, err
	}

	if row.ID != saved.ID || row.Project != saved.Project {
		return BGContainer{}, fmt.Errorf("background container %s changed identity", saved.UUID)
	}

	return row, nil
}

func (d *Docker) lookupBG(ctx context.Context, target string) (BGContainer, error) {
	if validBGUUID(target) {
		return d.inspectBG(ctx, target)
	}

	if !validBGName(target) {
		return BGContainer{}, fmt.Errorf("expected a full background UUID or valid alias")
	}

	match, err := d.findBGName(ctx, target)
	if err != nil {
		return BGContainer{}, err
	}

	if match.ID == "" {
		return BGContainer{}, fmt.Errorf("background container named %q not found", target)
	}

	row, err := d.inspectBG(ctx, match.UUID)
	if err != nil {
		return BGContainer{}, err
	}

	if row.ID != match.ID || row.Name != match.Name {
		return BGContainer{}, fmt.Errorf("background container named %q changed identity", target)
	}

	return row, nil
}

func (d *Docker) inspectBG(ctx context.Context, uuid string) (BGContainer, error) {
	name := bgPrefix + uuid
	inspectCtx, cancel := WithPreflightTimeout(ctx)
	defer cancel()

	reply, err := d.client.ContainerInspect(inspectCtx, name, moby.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return BGContainer{}, fmt.Errorf("background container %s not found", uuid)
		}

		return BGContainer{}, bgDaemonError("inspect", uuid, err)
	}

	c := reply.Container
	if c.Config != nil && c.ID != "" {
		if id, ok := bgIdentity(c.Name, c.Config.Labels); ok && id == uuid {
			row := BGContainer{
				UUID:    uuid,
				ID:      c.ID,
				Name:    c.Config.Labels[bgNameLabel],
				Project: c.Config.Labels[bgProjectLabel],
				Image:   c.Config.Image,
				Shell:   c.Config.Labels[bgShellLabel],
				Workdir: c.Config.WorkingDir,
				user:    c.Config.User,
			}

			if st := c.State; st != nil {
				row.State = string(st.Status)
				stable := !st.Paused && !st.Restarting
				stoppedState := st.Status == "created" || st.Status == "exited" || st.Status == "dead"

				row.running = stable && st.Running && st.Status == "running"
				row.stopped = stable && !st.Running && stoppedState
			}

			return row, nil
		}
	}

	return BGContainer{}, fmt.Errorf("background container %s not found", uuid)
}

func bgDaemonError(action, uuid string, err error) error {
	if strings.Contains(err.Error(), bgPrefix+uuid) {
		return fmt.Errorf(
			"%s background container %s: %s",
			action,
			uuid,
			strings.ReplaceAll(err.Error(), bgPrefix+uuid, uuid),
		)
	}

	return fmt.Errorf("%s background container %s: %w", action, uuid, err)
}
