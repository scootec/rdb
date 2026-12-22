package docker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/snapshot"
)

// VolumesDir is where rdb finds the named volumes of the Docker host, each in
// <VolumesDir>/<name>/_data. Snapshots record these paths.
const VolumesDir = "/var/lib/docker/volumes"

// ContainerInfo is a running container with rdb labels.
type ContainerInfo struct {
	ID   string
	Name string
	// Self is set for the container this process runs in, and MaybeSelf for
	// each that may be it when that cannot be determined.
	Self      bool
	MaybeSelf bool

	// Compose metadata
	Project string
	Service string

	BackupConfig

	// All environment variables of the container (for DB credentials)
	Env map[string]string

	// Mounts reported by Docker
	Mounts []container.MountPoint
}

// Client wraps the Docker Engine API client.
type Client struct {
	cli *client.Client
	// selfID identifies the container this process runs in, see findSelf.
	selfID string
	// viaSocket is set if Docker is reached through its Unix socket.
	viaSocket bool
}

// New creates a new Client using the DOCKER_HOST environment variable (or default socket).
func New() (*Client, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("creating docker client: %w", err)
	}
	return &Client{
		cli:       cli,
		selfID:    ownContainerID(),
		viaSocket: strings.HasPrefix(cli.DaemonHost(), "unix://"),
	}, nil
}

// Close releases the underlying Docker client resources.
func (c *Client) Close() error {
	return c.cli.Close()
}

// IdleContainer is a container with rdb labels that is not running, and so
// cannot be backed up.
type IdleContainer struct {
	Name     string
	State    string
	OptedOut bool // see BackupConfig.OptedOut
}

// Inventory is every container that has at least one rdb.* label. Compose
// one-off containers (`docker compose run`) are left out: they copy their
// service's labels but are never the service's backup target.
type Inventory struct {
	Running []ContainerInfo
	Idle    []IdleContainer // exited, restarting, paused, ...
}

// inventoryAttempts is how often the containers are listed when one
// disappears before it could be inspected.
const inventoryAttempts = 3

// Inventory looks up all containers with rdb labels.
func (c *Client) Inventory(ctx context.Context) (Inventory, error) {
	for attempt := 1; ; attempt++ {
		inv, vanished, err := c.takeInventory(ctx)
		if err != nil {
			return Inventory{}, err
		}
		if len(vanished) == 0 {
			return inv, nil
		}
		// A container that is being recreated comes back under a new ID, so
		// look again instead of leaving its replacement out.
		if attempt == inventoryAttempts {
			log.Warn().Strs("containers", vanished).Msg("containers were removed while looking them up, leaving them out")
			return inv, nil
		}
	}
}

// takeInventory lists the containers once. vanished names those that were
// removed between being listed and being inspected.
func (c *Client) takeInventory(ctx context.Context) (inv Inventory, vanished []string, err error) {
	list, err := c.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return Inventory{}, nil, fmt.Errorf("listing containers: %w", err)
	}

	self := c.findSelf(list.Items)
	for _, ctr := range list.Items {
		if !hasRDBLabel(ctr.Labels) || strings.EqualFold(ctr.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		state := ctr.State
		if state == container.StateRunning {
			res, err := c.cli.ContainerInspect(ctx, ctr.ID, client.ContainerInspectOptions{})
			if cerrdefs.IsNotFound(err) {
				vanished = append(vanished, summaryName(ctr))
				continue
			}
			if err != nil {
				return Inventory{}, nil, fmt.Errorf("inspecting container %s: %w", summaryName(ctr), err)
			}
			// It may have stopped since it was listed.
			if res.Container.State == nil || res.Container.State.Status == container.StateRunning {
				info := containerInfo(res.Container)
				info.Self = ctr.ID == self.id
				info.MaybeSelf = self.candidates[ctr.ID]
				inv.Running = append(inv.Running, info)
				continue
			}
			state = res.Container.State.Status
		}
		inv.Idle = append(inv.Idle, IdleContainer{
			Name:     summaryName(ctr),
			State:    string(state),
			OptedOut: parseLabels(ctr.Labels).OptedOut,
		})
	}
	return inv, vanished, nil
}

func containerInfo(inspect container.InspectResponse) ContainerInfo {
	return ContainerInfo{
		ID:           inspect.ID,
		Name:         strings.TrimPrefix(inspect.Name, "/"),
		Project:      inspect.Config.Labels["com.docker.compose.project"],
		Service:      inspect.Config.Labels["com.docker.compose.service"],
		BackupConfig: parseLabels(inspect.Config.Labels),
		Env:          parseEnvSlice(inspect.Config.Env),
		Mounts:       inspect.Mounts,
	}
}

func summaryName(ctr container.Summary) string {
	if len(ctr.Names) == 0 {
		return ctr.ID
	}
	return strings.TrimPrefix(ctr.Names[0], "/")
}

// ActiveContainer is a container with live processes, or one about to have
// them: running, paused or restarting.
type ActiveContainer struct {
	ID   string
	Name string
	// Self is set for the container this process runs in, and MaybeSelf for
	// each that may be it when that cannot be determined.
	Self      bool
	MaybeSelf bool
	Mounts    []container.MountPoint
}

// ActiveContainers lists all active containers, whatever their labels, most
// recently created first.
func (c *Client) ActiveContainers(ctx context.Context) ([]ActiveContainer, error) {
	// Docker lists the newest containers first. Everything is listed rather
	// than filtered by status so that no state is missed by omission.
	list, err := c.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	self := c.findSelf(list.Items)
	var active []ActiveContainer
	for _, ctr := range list.Items {
		switch ctr.State {
		case container.StateCreated, container.StateExited, container.StateDead, container.StateRemoving:
			continue
		}
		active = append(active, ActiveContainer{
			ID:        ctr.ID,
			Name:      summaryName(ctr),
			Self:      ctr.ID == self.id,
			MaybeSelf: self.candidates[ctr.ID],
			Mounts:    ctr.Mounts,
		})
	}
	return active, nil
}

// VolumeDevice returns the host directory that backs the named volume if it was
// created with one (driver_opts "o: bind" and "device: /srv/data"). Such a
// volume and a bind mount of that directory are the same files, which the
// volume's own path does not show. It returns "" for any other volume, and
// for one that does not exist.
func (c *Client) VolumeDevice(ctx context.Context, name string) (string, error) {
	res, err := c.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspecting volume %s: %w", name, err)
	}
	if res.Volume.Driver != "local" {
		return "", nil
	}
	for _, option := range strings.Split(res.Volume.Options["o"], ",") {
		if option = strings.TrimSpace(option); option == "bind" || option == "rbind" {
			return res.Volume.Options["device"], nil
		}
	}
	return "", nil
}

// StopTimeout is how long a container gets to exit after the stop signal
// before Docker kills it.
const StopTimeout = 30 * time.Second

// RunState is what matters about a container when stopping and restarting it.
type RunState struct {
	// Running is also true for a paused or restarting container, as it is in
	// Docker: starting it is a no-op and it has to be stopped to be at rest.
	Running bool
	// AutoRemove is set for a container that Docker deletes once it stops.
	AutoRemove bool
}

// RunState looks up whether the given container is running.
func (c *Client) RunState(ctx context.Context, containerID string) (RunState, error) {
	res, err := c.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return RunState{}, err
	}
	return RunState{
		Running:    res.Container.State != nil && res.Container.State.Running,
		AutoRemove: res.Container.HostConfig != nil && res.Container.HostConfig.AutoRemove,
	}, nil
}

// StopContainer stops the given container. Docker completes the stop even if
// ctx is cancelled before it has.
func (c *Client) StopContainer(ctx context.Context, containerID string) error {
	timeout := int(StopTimeout.Seconds())
	_, err := c.cli.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &timeout})
	return err
}

// StartContainer starts the given container. It does nothing if the container
// is running, which includes one that is still being stopped.
func (c *Client) StartContainer(ctx context.Context, containerID string) error {
	_, err := c.cli.ContainerStart(ctx, containerID, client.ContainerStartOptions{})
	return err
}

// ErrContainerNotFound is returned by FindContainer when no running container
// matches the given snapshot. Callers can use errors.Is to
// distinguish "not running" from other lookup failures.
var ErrContainerNotFound = errors.New("no running container found")

// FindContainer locates the running container a snapshot was taken from.
// Returns ErrContainerNotFound if nothing matches, or an error if multiple containers match.
func (c *Client) FindContainer(ctx context.Context, id snapshot.Identity) (*ContainerInfo, error) {
	inv, err := c.Inventory(ctx)
	if err != nil {
		return nil, err
	}

	var matches []ContainerInfo
	for _, ctr := range inv.Running {
		if id.BelongsTo(ctr.Project, ctr.Service, ctr.Name) {
			matches = append(matches, ctr)
		}
	}

	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("%w for project=%q service=%q", ErrContainerNotFound, id.Project, id.Service)
	case 1:
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("multiple containers match project=%q service=%q — cannot determine restore target", id.Project, id.Service)
	}
}

func parseEnvSlice(envSlice []string) map[string]string {
	m := make(map[string]string, len(envSlice))
	for _, e := range envSlice {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 {
			m[parts[0]] = parts[1]
		}
	}
	return m
}
