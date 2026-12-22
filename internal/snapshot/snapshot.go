// Package snapshot defines what an rdb snapshot is a backup of, and how that
// identity is recorded in a restic repository and read back.
//
// The tags and dump paths produced here are a persisted format: retention
// groups snapshots by paths and tags, so changing either — even the order of
// the tags — splits existing backups into groups that no longer age out
// together.
package snapshot

import (
	"path"
	"strings"
)

// ManagedTag marks every snapshot created by rdb. Listing and retention filter
// on it so foreign snapshots in a shared repository are never touched.
const ManagedTag = "rdb"

// PartialTag marks a snapshot created from a database dump that later
// reported failure and could not be deleted. Such snapshots hold truncated
// data and are excluded from listing and restore.
const PartialTag = "partial"

// IncompleteTag marks a snapshot of a volume from which files are missing
// because they could not be read. It can be restored, but the absence of a
// file in it says nothing.
const IncompleteTag = "incomplete"

const (
	projectPrefix = "project:"
	servicePrefix = "service:"
)

// Kind is what a snapshot contains: a volume, or a dump of one of the
// supported database types.
type Kind string

const (
	Volume   Kind = "volume"
	Postgres Kind = "postgres"
	MySQL    Kind = "mysql"
	MariaDB  Kind = "mariadb"
)

// IsDatabase reports whether the snapshot holds a database dump.
func (k Kind) IsDatabase() bool {
	switch k {
	case Postgres, MySQL, MariaDB:
		return true
	}
	return false
}

// Identity is what a snapshot is a backup of. When read back from tags, any
// field whose tag is missing is left empty.
type Identity struct {
	Kind    Kind
	Project string // Compose project, empty for a container outside Compose
	Service string // Compose service, or the container name if it has none
	Partial bool   // truncated dump, see PartialTag

	Incomplete bool // files are missing, see IncompleteTag
}

// New returns the identity of a backup taken from the given container. A
// container without a Compose service is identified by its name instead.
func New(kind Kind, project, service, containerName string) Identity {
	if service == "" {
		service = containerName
	}
	return Identity{Kind: kind, Project: project, Service: service}
}

// Parse reads an identity back from a snapshot's tags. The first tag wins
// where several match: rdb writes its own tags at creation, so any later
// duplicate was added by someone else.
func Parse(tags []string) Identity {
	var id Identity
	id.Project = tagValue(tags, projectPrefix)
	id.Service = tagValue(tags, servicePrefix)
	for _, tag := range tags {
		if tag == PartialTag {
			id.Partial = true
		}
		if tag == IncompleteTag {
			id.Incomplete = true
		}
		if kind := Kind(tag); id.Kind == "" && (kind == Volume || kind.IsDatabase()) {
			id.Kind = kind
		}
	}
	return id
}

// tagValue returns the rest of the first tag with the given prefix, or "" if
// there is none.
func tagValue(tags []string, prefix string) string {
	for _, tag := range tags {
		if value, ok := strings.CutPrefix(tag, prefix); ok {
			return value
		}
	}
	return ""
}

// Tags returns the restic tags that record the identity.
func (id Identity) Tags() []string {
	tags := []string{ManagedTag, string(id.Kind)}
	if id.Project != "" {
		tags = append(tags, projectPrefix+id.Project)
	}
	tags = append(tags, servicePrefix+id.Service)
	if id.Partial {
		tags = append(tags, PartialTag)
	}
	if id.Incomplete {
		tags = append(tags, IncompleteTag)
	}
	return tags
}

// DumpPath returns the file name a database dump is stored under in its
// snapshot. It has no meaning for volumes, which keep their host path.
func (id Identity) DumpPath() string {
	segments := []string{"databases"}
	if id.Project != "" {
		segments = append(segments, id.Project)
	}
	segments = append(segments, id.Service, string(id.Kind), "all_databases.sql")
	return path.Join(segments...)
}

// BelongsTo reports whether the snapshot was taken from the given container.
// The snapshot does not record whether its service is a Compose service or a
// container name (see New), so either may match. A snapshot without a service
// tag belongs to no container: an empty service would otherwise match every
// container outside Compose.
func (id Identity) BelongsTo(project, service, containerName string) bool {
	if id.Service == "" {
		return false
	}
	return project == id.Project && (service == id.Service || containerName == id.Service)
}
