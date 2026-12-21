package docker

import (
	"os"
	"regexp"
	"strings"

	"github.com/moby/moby/api/types/container"
)

// ownContainerID returns the ID of the container this process runs in, or a
// prefix of it, or "" when it does not appear to run in one.
//
// Docker mounts /etc/hostname, /etc/hosts and /etc/resolv.conf from a
// directory named after the container. The host name is only a fallback: it is
// the short ID by default, but can be set to anything.
func ownContainerID() string {
	mountinfo, _ := os.ReadFile("/proc/self/mountinfo")
	hostname, _ := os.Hostname()
	return parseOwnContainerID(string(mountinfo), hostname)
}

var (
	containerFile = regexp.MustCompile(`/([0-9a-f]{64})/(?:.*/)?(?:hostname|hosts|resolv\.conf)$`)
	shortID       = regexp.MustCompile(`^[0-9a-f]{12}$`)
)

func parseOwnContainerID(mountinfo, hostname string) string {
	for _, line := range strings.Split(mountinfo, "\n") {
		// Fields 4 and 5 are the mount's root within its filesystem and the
		// mount point.
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		switch fields[4] {
		case "/etc/hostname", "/etc/hosts", "/etc/resolv.conf":
			if match := containerFile.FindStringSubmatch(fields[3]); match != nil {
				return match[1]
			}
		}
	}
	if shortID.MatchString(hostname) {
		return hostname
	}
	return ""
}

// isSelf reports whether the container with the given ID, one of all, is the
// one this process runs in.
//
// A container that shares another's network (network_mode: "service:vpn")
// also gets that container's files and host name, so selfID then names the
// other one. The two are told apart by the Docker socket, which rdb needs. If
// that does not single one out, neither counts as this one: leaving a real
// user of a volume out of the restore check would be worse than including rdb.
func (c *Client) isSelf(id string, all []container.Summary) bool {
	if c.selfID == "" {
		return false
	}
	var candidates []container.Summary
	shared := false
	for _, ctr := range all {
		owner, joined := strings.CutPrefix(ctr.HostConfig.NetworkMode, "container:")
		if strings.HasPrefix(ctr.ID, c.selfID) || (joined && strings.HasPrefix(owner, c.selfID)) {
			candidates = append(candidates, ctr)
			shared = shared || joined
		}
	}
	if !shared {
		return len(candidates) == 1 && candidates[0].ID == id
	}

	var withSocket []string
	for _, ctr := range candidates {
		for _, m := range ctr.Mounts {
			if strings.HasSuffix(m.Destination, "/docker.sock") {
				withSocket = append(withSocket, ctr.ID)
				break
			}
		}
	}
	return len(withSocket) == 1 && withSocket[0] == id
}
