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

// self is which of a list of containers this process runs in.
type self struct {
	id string // empty if it is none of them, or unclear
	// candidates are the containers it may be when that is unclear.
	candidates map[string]bool
}

// findSelf works out which of all containers this process runs in.
//
// A container that shares another's network (network_mode: "service:vpn")
// also gets that container's files and host name, so selfID then names the
// other one. If rdb talks to Docker through its socket, the one that mounts
// the socket is rdb. Otherwise, or if that does not single one out, it stays
// unclear: such a container must not be stopped, as it may be this one, and
// not be ignored either, as it may be another one.
func (c *Client) findSelf(all []container.Summary) self {
	if c.selfID == "" {
		return self{}
	}
	candidates := map[string]bool{}
	var id string
	var withSocket []string
	shared := false
	for _, ctr := range all {
		owner, joined := strings.CutPrefix(ctr.HostConfig.NetworkMode, "container:")
		named := strings.HasPrefix(ctr.ID, c.selfID) || (joined && strings.HasPrefix(owner, c.selfID))
		if !named {
			continue
		}
		id = ctr.ID
		candidates[ctr.ID] = true
		shared = shared || joined
		if mountsSocket(ctr) {
			withSocket = append(withSocket, ctr.ID)
		}
	}
	switch {
	case !shared && len(candidates) <= 1:
		return self{id: id}
	case c.viaSocket && len(withSocket) == 1:
		return self{id: withSocket[0]}
	default:
		return self{candidates: candidates}
	}
}

func mountsSocket(ctr container.Summary) bool {
	for _, m := range ctr.Mounts {
		if strings.HasSuffix(m.Destination, "/docker.sock") {
			return true
		}
	}
	return false
}
