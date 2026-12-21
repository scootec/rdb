package docker

import (
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func TestParseOwnContainerID(t *testing.T) {
	id := strings.Repeat("0123456789abcdef", 4)
	other := strings.Repeat("f", 64)
	line := func(root, mountPoint string) string {
		return "406 396 0:38 " + root + " " + mountPoint + " rw,noatime - btrfs /dev/vdb1 rw\n"
	}
	tests := []struct {
		name, mountinfo, hostname, want string
	}{
		{"hosts file", line("/", "/data") + line("/docker/containers/"+id+"/hosts", "/etc/hosts"), "rdb", id},
		{"podman", line("/overlay-containers/"+id+"/userdata/hostname", "/etc/hostname"), "rdb", id},
		{"files of another container are ignored", line("/docker/containers/"+other+"/hosts", "/mnt/hosts"), "0123456789ab", "0123456789ab"},
		{"default host name", "", "0123456789ab", "0123456789ab"},
		{"not in a container", line("/", "/"), "my-server", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseOwnContainerID(tt.mountinfo, tt.hostname); got != tt.want {
				t.Errorf("parseOwnContainerID() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFindSelf(t *testing.T) {
	ctr := func(id, network string, mounts ...string) container.Summary {
		s := container.Summary{ID: id}
		s.HostConfig.NetworkMode = network
		for _, m := range mounts {
			s.Mounts = append(s.Mounts, container.MountPoint{Destination: m})
		}
		return s
	}
	const socket = "/var/run/docker.sock"
	tests := []struct {
		name   string
		selfID string
		tcp    bool
		all    []container.Summary
		want   string
		maybe  []string
	}{
		{"own ID", "aaa", false, []container.Summary{ctr("aaa1", "app_default"), ctr("bbb1", "host", socket)}, "aaa1", nil},
		{"own ID over TCP", "aaa", true, []container.Summary{ctr("aaa1", "app_default"), ctr("bbb1", "host", socket)}, "aaa1", nil},
		{"not in a container", "", false, []container.Summary{ctr("aaa1", "app_default")}, "", nil},
		{"other Docker host", "ccc", true, []container.Summary{ctr("aaa1", "app_default")}, "", nil},
		{"shares the network of a VPN", "bbb", false, []container.Summary{ctr("aaa1", "container:bbb1", socket), ctr("bbb1", "bridge")}, "aaa1", nil},
		{"shares its own network", "aaa", false, []container.Summary{ctr("aaa1", "bridge", socket), ctr("bbb1", "container:aaa1")}, "aaa1", nil},
		{"nobody has the socket", "aaa", false, []container.Summary{ctr("aaa1", "bridge"), ctr("bbb1", "container:aaa1"), ctr("ccc1", "bridge")}, "", []string{"aaa1", "bbb1"}},
		{"both have the socket", "aaa", false, []container.Summary{ctr("aaa1", "bridge", socket), ctr("bbb1", "container:aaa1", socket)}, "", []string{"aaa1", "bbb1"}},
		// The one with the socket is then rather the proxy than rdb.
		{"shares the network of a socket proxy", "bbb", true, []container.Summary{ctr("aaa1", "container:bbb1"), ctr("bbb1", "bridge", socket)}, "", []string{"aaa1", "bbb1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{selfID: tt.selfID, viaSocket: !tt.tcp}
			got := c.findSelf(tt.all)
			if got.id != tt.want {
				t.Errorf("self = %q, want %q", got.id, tt.want)
			}
			if len(got.candidates) != len(tt.maybe) {
				t.Errorf("candidates = %v, want %q", got.candidates, tt.maybe)
			}
			for _, id := range tt.maybe {
				if !got.candidates[id] {
					t.Errorf("candidates = %v, want %q", got.candidates, tt.maybe)
				}
			}
		})
	}
}
