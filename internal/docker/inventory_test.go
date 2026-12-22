package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/scootec/rdb/internal/snapshot"
)

// fakeDaemon serves container listings and inspections. Each listing takes
// the next entry of lists, and the last one repeats.
type fakeDaemon struct {
	lists   [][]container.Summary
	inspect map[string]container.InspectResponse
	listed  int
	volumes map[string]string // JSON by name
}

func (f *fakeDaemon) client(t *testing.T) *Client {
	t.Helper()
	reply := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1.47/containers/json", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("all") != "1" {
			t.Error("only running containers were listed")
		}
		if len(f.lists) == 0 {
			reply(w, http.StatusInternalServerError, map[string]string{"message": "daemon is broken"})
			return
		}
		reply(w, http.StatusOK, f.lists[min(f.listed, len(f.lists)-1)])
		f.listed++
	})
	mux.HandleFunc("GET /v1.47/containers/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		if ctr, ok := f.inspect[r.PathValue("id")]; ok {
			reply(w, http.StatusOK, ctr)
			return
		}
		reply(w, http.StatusNotFound, map[string]string{"message": "No such container"})
	})
	mux.HandleFunc("GET /v1.47/volumes/{name}", func(w http.ResponseWriter, r *http.Request) {
		switch body, ok := f.volumes[r.PathValue("name")]; {
		case !ok:
			reply(w, http.StatusNotFound, map[string]string{"message": "no such volume"})
		case body == "":
			reply(w, http.StatusInternalServerError, map[string]string{"message": "driver is broken"})
		default:
			reply(w, http.StatusOK, json.RawMessage(body))
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cli, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.47"))
	if err != nil {
		t.Fatalf("creating client: %v", err)
	}
	t.Cleanup(func() { cli.Close() })
	return &Client{cli: cli}
}

func (f *fakeDaemon) add(id string, state container.ContainerState, labels map[string]string) container.Summary {
	if f.inspect == nil {
		f.inspect = map[string]container.InspectResponse{}
	}
	f.inspect[id] = container.InspectResponse{
		ID: id, Name: "/" + id + "-name",
		State:      &container.State{Status: state, Running: state != container.StateExited},
		Config:     &container.Config{Labels: labels, Env: []string{"A=b"}},
		HostConfig: &container.HostConfig{AutoRemove: id == "auto"},
	}
	return container.Summary{ID: id, Names: []string{"/" + id + "-name"}, State: state, Labels: labels}
}

func names(inv Inventory) (running, idle []string) {
	for _, ctr := range inv.Running {
		running = append(running, ctr.Name)
	}
	for _, ctr := range inv.Idle {
		idle = append(idle, ctr.Name+" "+ctr.State)
	}
	return running, idle
}

func TestInventory(t *testing.T) {
	db := map[string]string{"rdb.postgres": "true", "com.docker.compose.project": "app", "com.docker.compose.service": "db"}
	oneOff := map[string]string{"rdb.postgres": "true", "com.docker.compose.oneoff": "True"}
	f := &fakeDaemon{}
	f.lists = [][]container.Summary{{
		f.add("db", container.StateRunning, db),
		f.add("plain", container.StateRunning, map[string]string{"foo": "bar"}),
		f.add("oneoff-running", container.StateRunning, oneOff),
		f.add("oneoff-exited", container.StateExited, oneOff),
		f.add("exited", container.StateExited, db),
		f.add("paused", container.StatePaused, db),
		f.add("restarting", container.StateRestarting, db),
		f.add("off", container.StateExited, map[string]string{"rdb.volumes": "false"}),
		f.add("stopping", container.StateRunning, db),
	}}
	// This one stops between the listing and its inspection.
	f.add("stopping", container.StateExited, db)

	inv, err := f.client(t).Inventory(context.Background())
	if err != nil {
		t.Fatalf("Inventory() error = %v", err)
	}
	running, idle := names(inv)
	if want := []string{"db-name"}; !reflect.DeepEqual(running, want) {
		t.Errorf("running = %q, want %q", running, want)
	}
	if want := []string{"exited-name exited", "paused-name paused", "restarting-name restarting", "off-name exited", "stopping-name exited"}; !reflect.DeepEqual(idle, want) {
		t.Errorf("idle = %q, want %q", idle, want)
	}
	if inv.Idle[0].OptedOut || !inv.Idle[3].OptedOut {
		t.Errorf("idle = %+v, want only off-name opted out", inv.Idle)
	}
	ctr := inv.Running[0]
	if ctr.ID != "db" || ctr.Project != "app" || ctr.Service != "db" || !ctr.PostgresEnabled || ctr.Env["A"] != "b" {
		t.Errorf("container = %+v", ctr)
	}
}

func TestInventoryWhenContainerDisappears(t *testing.T) {
	labels := map[string]string{"rdb.volumes": "true"}
	f := &fakeDaemon{}
	app, old, recreated := f.add("app", container.StateRunning, labels), f.add("old", container.StateRunning, labels), f.add("new", container.StateRunning, labels)
	delete(f.inspect, "old")

	t.Run("replacement is found", func(t *testing.T) {
		f.listed, f.lists = 0, [][]container.Summary{{old, app}, {recreated, app}}
		inv, err := f.client(t).Inventory(context.Background())
		if err != nil {
			t.Fatalf("Inventory() error = %v", err)
		}
		if running, _ := names(inv); !reflect.DeepEqual(running, []string{"new-name", "app-name"}) {
			t.Errorf("running = %q, want the replacement and app", running)
		}
	})
	t.Run("the others are kept", func(t *testing.T) {
		f.listed, f.lists = 0, [][]container.Summary{{old, app}}
		inv, err := f.client(t).Inventory(context.Background())
		if err != nil {
			t.Fatalf("Inventory() error = %v", err)
		}
		if running, _ := names(inv); !reflect.DeepEqual(running, []string{"app-name"}) {
			t.Errorf("running = %q, want app", running)
		}
	})
}

func TestListingFailure(t *testing.T) {
	c := (&fakeDaemon{}).client(t)
	_, inventoryErr := c.Inventory(context.Background())
	_, activeErr := c.ActiveContainers(context.Background())
	_, findErr := c.FindContainer(context.Background(), snapshot.Identity{Service: "db"})
	for _, err := range []error{inventoryErr, activeErr, findErr} {
		if err == nil || !strings.Contains(err.Error(), "daemon is broken") || errors.Is(err, ErrContainerNotFound) {
			t.Errorf("error = %v, want the daemon's", err)
		}
	}
}

func TestFindContainer(t *testing.T) {
	labels := func(service string) map[string]string {
		return map[string]string{"rdb.mysql": "true", "com.docker.compose.project": "app", "com.docker.compose.service": service}
	}
	f := &fakeDaemon{}
	f.lists = [][]container.Summary{{
		f.add("db", container.StateRunning, labels("db")),
		f.add("scaled1", container.StateRunning, labels("scaled")),
		f.add("scaled2", container.StateRunning, labels("scaled")),
		f.add("exited", container.StateExited, labels("old")),
	}}
	c := f.client(t)
	find := func(service string) (*ContainerInfo, error) {
		return c.FindContainer(context.Background(), snapshot.Identity{Project: "app", Service: service})
	}

	if ctr, err := find("db"); err != nil || ctr.ID != "db" {
		t.Errorf("FindContainer(db) = %+v, %v", ctr, err)
	}
	if _, err := find("scaled"); err == nil || errors.Is(err, ErrContainerNotFound) {
		t.Errorf("FindContainer(scaled) error = %v, want an ambiguity", err)
	}
	if _, err := find("old"); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("FindContainer(old) error = %v, want ErrContainerNotFound", err)
	}
}

func TestActiveContainers(t *testing.T) {
	f := &fakeDaemon{}
	var list []container.Summary
	for _, state := range []container.ContainerState{"running", "paused", "restarting", "created", "exited", "dead", "removing"} {
		list = append(list, f.add(string(state), state, nil))
	}
	list[0].Mounts = []container.MountPoint{{Type: "volume", Name: "data", RW: true}}
	f.lists = [][]container.Summary{list}
	c := f.client(t)
	c.selfID = "paused"

	got, err := c.ActiveContainers(context.Background())
	if err != nil {
		t.Fatalf("ActiveContainers() error = %v", err)
	}
	want := []ActiveContainer{
		{ID: "running", Name: "running-name", Mounts: list[0].Mounts},
		{ID: "paused", Name: "paused-name", Self: true},
		{ID: "restarting", Name: "restarting-name"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ActiveContainers() = %+v, want %+v", got, want)
	}
}

func TestRunState(t *testing.T) {
	f := &fakeDaemon{}
	f.add("paused", container.StatePaused, nil)
	f.add("exited", container.StateExited, nil)
	f.add("auto", container.StateRunning, nil)
	c := f.client(t)
	for id, want := range map[string]RunState{"paused": {Running: true}, "exited": {}, "auto": {Running: true, AutoRemove: true}} {
		if got, err := c.RunState(context.Background(), id); err != nil || got != want {
			t.Errorf("RunState(%s) = %+v, %v; want %+v", id, got, err, want)
		}
	}
	if _, err := c.RunState(context.Background(), "gone"); err == nil {
		t.Error("RunState() of a missing container succeeded")
	}
}

func TestVolumeDevice(t *testing.T) {
	c := (&fakeDaemon{volumes: map[string]string{
		"plain":  `{"Driver":"local","Options":null}`,
		"bind":   `{"Driver":"local","Options":{"type":"none","o":"bind","device":"/srv/data"}}`,
		"rbind":  `{"Driver":"local","Options":{"type":"none","o":"rw, rbind","device":"/srv/data"}}`,
		"nfs":    `{"Driver":"local","Options":{"type":"nfs","o":"addr=10.0.0.1","device":":/export"}}`,
		"plugin": `{"Driver":"other","Options":{"o":"bind","device":"/srv/data"}}`,
		"broken": "",
	}}).client(t)
	for name, want := range map[string]string{"plain": "", "bind": "/srv/data", "rbind": "/srv/data", "nfs": "", "plugin": "", "missing": ""} {
		if got, err := c.VolumeDevice(context.Background(), name); err != nil || got != want {
			t.Errorf("VolumeDevice(%s) = %q, %v; want %q", name, got, err, want)
		}
	}
	if _, err := c.VolumeDevice(context.Background(), "broken"); err == nil || !strings.Contains(err.Error(), "driver is broken") {
		t.Errorf("VolumeDevice(broken) error = %v, want the daemon's", err)
	}
}

func TestSharedNetworkMarksPossibleSelf(t *testing.T) {
	labels := map[string]string{"rdb.volumes": "true"}
	f := &fakeDaemon{}
	owner, joined, other := f.add("vpn", container.StateRunning, labels), f.add("rdb", container.StateRunning, labels), f.add("app", container.StateRunning, labels)
	joined.HostConfig.NetworkMode = "container:vpn"
	f.lists = [][]container.Summary{{owner, joined, other}}
	c := f.client(t)
	c.selfID = "vpn"

	inv, err := c.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	active, err := c.ActiveContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, true, false} {
		if inv.Running[i].MaybeSelf != want || inv.Running[i].Self || active[i].MaybeSelf != want || active[i].Self {
			t.Errorf("%s: MaybeSelf = %t and %t, want %t and not Self", active[i].Name, inv.Running[i].MaybeSelf, active[i].MaybeSelf, want)
		}
	}
}
