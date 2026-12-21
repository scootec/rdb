package restore

import (
	"path"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/scootec/rdb/internal/docker"
)

// usersOf returns the containers that may be writing to any of the given
// paths, in the given order. rdb's own container is never one of them.
func usersOf(paths []string, active []docker.ActiveContainer) []docker.ActiveContainer {
	var users []docker.ActiveContainer
	for _, ctr := range active {
		if !ctr.Self && usesAny(ctr.Mounts, paths) {
			users = append(users, ctr)
		}
	}
	return users
}

func usesAny(mounts []container.MountPoint, paths []string) bool {
	for _, m := range mounts {
		for _, p := range paths {
			if uses(m, path.Clean(p)) {
				return true
			}
		}
	}
	return false
}

// uses reports whether a mount makes its container a user of path, a path
// about to be overwritten:
//
//   - A read-only mount does not. The container cannot have unsaved changes
//     that would corrupt the restored files, or be corrupted itself by losing
//     what it wrote.
//   - A mount of the same named volume does, whatever its source is: the
//     Docker data directory can be mounted into rdb from elsewhere.
//   - A mount of the path itself, or of something below it, does.
//   - A mount of a parent directory does too, unless that is so broad that it
//     holds all of Docker's volumes (/, /var/lib/docker/volumes, ...). Such a
//     mount is how backup and management tools see the whole host, including
//     another rdb. It says nothing about this path, and would make every
//     restore stop them.
func uses(m container.MountPoint, p string) bool {
	if !m.RW {
		return false
	}
	if name := volumeName(p); name != "" && m.Type == "volume" && m.Name == name {
		return true
	}
	if m.Source == "" {
		return false
	}
	source := path.Clean(m.Source)
	return within(source, p) || (within(p, source) && !within(docker.VolumesDir, source))
}

// volumeName returns the name of the volume that p belongs to, or "".
func volumeName(p string) string {
	rest, ok := strings.CutPrefix(p, docker.VolumesDir+"/")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, "/")
	return name
}

// within reports whether the clean path p is dir or lies below it.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}
