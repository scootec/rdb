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

func TestIsSelf(t *testing.T) {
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
		all    []container.Summary
		want   string
	}{
		{"own ID", "aaa", []container.Summary{ctr("aaa1", "app_default"), ctr("bbb1", "host", socket)}, "aaa1"},
		{"not in a container", "", []container.Summary{ctr("aaa1", "app_default")}, ""},
		{"other Docker host", "ccc", []container.Summary{ctr("aaa1", "app_default")}, ""},
		{"shares the network of a VPN", "bbb", []container.Summary{ctr("aaa1", "container:bbb1", socket), ctr("bbb1", "bridge")}, "aaa1"},
		{"shares its own network", "aaa", []container.Summary{ctr("aaa1", "bridge", socket), ctr("bbb1", "container:aaa1")}, "aaa1"},
		{"ambiguous", "aaa", []container.Summary{ctr("aaa1", "bridge"), ctr("bbb1", "container:aaa1")}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{selfID: tt.selfID}
			for _, ctr := range tt.all {
				if got := c.isSelf(ctr.ID, tt.all); got != (ctr.ID == tt.want) {
					t.Errorf("isSelf(%s) = %t, want self to be %q", ctr.ID, got, tt.want)
				}
			}
		})
	}
}
