package docker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/rs/zerolog/log"
	"github.com/scootec/rdb/internal/snapshot"
)

const labelPrefix = "rdb."

// DefaultHookTimeout bounds a pre/post-backup script when no
// rdb.{pre,post}-backup.timeout label is set.
const DefaultHookTimeout = 15 * time.Minute

// ContainerInfo holds parsed backup configuration for a single container.
type ContainerInfo struct {
	ID   string
	Name string

	// Compose metadata
	Project string
	Service string

	// Volume backup config
	VolumesEnabled         bool
	VolumesInclude         []string
	VolumesExclude         []string
	VolumeStopDuringBackup bool

	// Database backup config
	PostgresEnabled bool
	MySQLEnabled    bool
	MariaDBEnabled  bool

	// Backup script hooks, run inside the container via `sh -c`
	PreBackupCmd      string
	PreBackupTimeout  time.Duration
	PostBackupCmd     string
	PostBackupTimeout time.Duration

	// All environment variables of the container (for DB credentials)
	Env map[string]string

	// Mounts reported by Docker
	Mounts []container.MountPoint
}

// Client wraps the Docker Engine API client.
type Client struct {
	cli *client.Client
}

// New creates a new Client using the DOCKER_HOST environment variable (or default socket).
func New() (*Client, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("creating docker client: %w", err)
	}
	return &Client{cli: cli}, nil
}

// Close releases the underlying Docker client resources.
func (c *Client) Close() error {
	return c.cli.Close()
}

// DiscoverContainers lists all running containers that have at least one rdb.* label.
func (c *Client) DiscoverContainers(ctx context.Context) ([]ContainerInfo, error) {
	f := make(client.Filters).Add("status", "running")

	containers, err := c.cli.ContainerList(ctx, client.ContainerListOptions{Filters: f})
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	var result []ContainerInfo
	for _, ctr := range containers.Items {
		if !hasRDBLabel(ctr.Labels) {
			continue
		}
		info, err := c.parseContainer(ctx, ctr.ID, ctr.Labels)
		if err != nil {
			return nil, err
		}
		result = append(result, info)
	}
	return result, nil
}

// IdleContainer is a container with rdb labels that is not running, and so
// cannot be backed up.
type IdleContainer struct {
	Name  string
	State string
}

// DiscoverIdleContainers lists containers that have rdb labels but are not
// running (exited, restarting, paused, ...). Compose one-off containers
// (`docker compose run`) are ignored: they copy their service's labels but
// are never the service's backup target.
func (c *Client) DiscoverIdleContainers(ctx context.Context) ([]IdleContainer, error) {
	containers, err := c.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	return idleContainers(containers.Items), nil
}

func idleContainers(items []container.Summary) []IdleContainer {
	var result []IdleContainer
	for _, ctr := range items {
		if ctr.State == container.StateRunning || !hasRDBLabel(ctr.Labels) {
			continue
		}
		if strings.EqualFold(ctr.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		name := ctr.ID
		if len(ctr.Names) > 0 {
			name = strings.TrimPrefix(ctr.Names[0], "/")
		}
		result = append(result, IdleContainer{Name: name, State: string(ctr.State)})
	}
	return result
}

func hasRDBLabel(labels map[string]string) bool {
	for k := range labels {
		if strings.HasPrefix(k, labelPrefix) {
			return true
		}
	}
	return false
}

func (c *Client) parseContainer(ctx context.Context, id string, labels map[string]string) (ContainerInfo, error) {
	res, err := c.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return ContainerInfo{}, fmt.Errorf("inspecting container %s: %w", id, err)
	}
	inspect := res.Container

	name := strings.TrimPrefix(inspect.Name, "/")
	project := inspect.Config.Labels["com.docker.compose.project"]
	service := inspect.Config.Labels["com.docker.compose.service"]

	env := parseEnvSlice(inspect.Config.Env)

	info := ContainerInfo{
		ID:      id,
		Name:    name,
		Project: project,
		Service: service,
		Env:     env,
		Mounts:  inspect.Mounts,

		VolumesEnabled:         labelBool(labels, "rdb.volumes", false),
		VolumeStopDuringBackup: labelBool(labels, "rdb.volumes.stop-during-backup", false),
		PostgresEnabled:        labelBool(labels, "rdb.postgres", false),
		MySQLEnabled:           labelBool(labels, "rdb.mysql", false),
		MariaDBEnabled:         labelBool(labels, "rdb.mariadb", false),

		PreBackupCmd:      strings.TrimSpace(labels["rdb.pre-backup"]),
		PreBackupTimeout:  labelDuration(labels, "rdb.pre-backup.timeout", DefaultHookTimeout),
		PostBackupCmd:     strings.TrimSpace(labels["rdb.post-backup"]),
		PostBackupTimeout: labelDuration(labels, "rdb.post-backup.timeout", DefaultHookTimeout),
	}

	if inc := labels["rdb.volumes.include"]; inc != "" {
		info.VolumesInclude = splitComma(inc)
	}
	if exc := labels["rdb.volumes.exclude"]; exc != "" {
		info.VolumesExclude = splitComma(exc)
	}

	return info, nil
}

// ExecDumpReader is returned by ExecDump and provides access to stdout and
// stderr of the executed command.
type ExecDumpReader struct {
	*execReader
}

// ExecID returns the Docker exec ID for inspecting exit codes.
func (r *ExecDumpReader) ExecID() string {
	return r.execID
}

// ExecDump runs a command inside the target container and returns a reader for
// its stdout. Stderr is captured and available via the Stderr method after the
// reader is closed. The caller is responsible for closing the returned reader.
// Cancelling ctx closes the underlying connection and unblocks pending reads.
func (c *Client) ExecDump(ctx context.Context, containerID string, cmd []string, extraEnv []string) (*ExecDumpReader, int, error) {
	execConfig := client.ExecCreateOptions{
		Cmd:          cmd,
		Env:          extraEnv,
		AttachStdout: true,
		AttachStderr: true,
	}

	execID, err := c.cli.ExecCreate(ctx, containerID, execConfig)
	if err != nil {
		return nil, -1, fmt.Errorf("exec create: %w", err)
	}

	resp, err := c.cli.ExecAttach(ctx, execID.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, -1, fmt.Errorf("exec attach: %w", err)
	}

	return &ExecDumpReader{&execReader{
		cli:    c.cli,
		execID: execID.ID,
		conn:   resp.HijackedResponse,
		ctx:    ctx,
	}}, 0, nil
}

// StopContainer stops the given container.
func (c *Client) StopContainer(ctx context.Context, containerID string) error {
	timeout := 30
	_, err := c.cli.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &timeout})
	return err
}

// StartContainer starts the given container.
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
	containers, err := c.DiscoverContainers(ctx)
	if err != nil {
		return nil, err
	}

	var matches []ContainerInfo
	for _, ctr := range containers {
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

// --- helpers ---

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

func labelBool(labels map[string]string, key string, def bool) bool {
	v, ok := labels[key]
	if !ok {
		return def
	}
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "true" || v == "1" || v == "yes"
}

// labelDuration parses a Go duration label. A missing label returns def; an
// invalid or non-positive value is logged and falls back to def rather than
// failing discovery for the whole run over one typo.
func labelDuration(labels map[string]string, key string, def time.Duration) time.Duration {
	v, ok := labels[key]
	if !ok {
		return def
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		log.Warn().Str("label", key).Str("value", v).Dur("default", def).
			Msg("invalid duration label, using default")
		return def
	}
	return d
}

func splitComma(s string) []string {
	parts := strings.Split(s, ",")
	var result []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}
