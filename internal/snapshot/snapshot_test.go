package snapshot

import (
	"reflect"
	"testing"
)

// TestPersistedFormat pins the tags and dump paths with literal strings.
// Existing repositories depend on them: a failure here means retention would
// no longer group new snapshots with old ones, so fix the code, not the test.
// Each identity must also survive being written and read back.
func TestPersistedFormat(t *testing.T) {
	tests := []struct {
		name     string
		id       Identity
		wantTags []string
		wantPath string // empty for volumes, which have no dump path
	}{
		{"volume, project and service", New(Volume, "myapp", "app", "myapp-app-1"),
			[]string{"rdb", "volume", "project:myapp", "service:app"}, ""},
		{"volume, project only", New(Volume, "myapp", "", "standalone"),
			[]string{"rdb", "volume", "project:myapp", "service:standalone"}, ""},
		{"volume, service only", New(Volume, "", "app", "standalone"),
			[]string{"rdb", "volume", "service:app"}, ""},
		{"volume, neither", New(Volume, "", "", "standalone"),
			[]string{"rdb", "volume", "service:standalone"}, ""},

		{"postgres, project and service", New(Postgres, "myapp", "db", "myapp-db-1"),
			[]string{"rdb", "postgres", "project:myapp", "service:db"}, "databases/myapp/db/postgres/all_databases.sql"},
		{"postgres, project only", New(Postgres, "myapp", "", "standalone"),
			[]string{"rdb", "postgres", "project:myapp", "service:standalone"}, "databases/myapp/standalone/postgres/all_databases.sql"},
		{"postgres, service only", New(Postgres, "", "db", "standalone"),
			[]string{"rdb", "postgres", "service:db"}, "databases/db/postgres/all_databases.sql"},
		{"postgres, neither", New(Postgres, "", "", "standalone"),
			[]string{"rdb", "postgres", "service:standalone"}, "databases/standalone/postgres/all_databases.sql"},

		{"mysql, project and service", New(MySQL, "myapp", "db", "myapp-db-1"),
			[]string{"rdb", "mysql", "project:myapp", "service:db"}, "databases/myapp/db/mysql/all_databases.sql"},
		{"mysql, project only", New(MySQL, "myapp", "", "standalone"),
			[]string{"rdb", "mysql", "project:myapp", "service:standalone"}, "databases/myapp/standalone/mysql/all_databases.sql"},
		{"mysql, service only", New(MySQL, "", "db", "standalone"),
			[]string{"rdb", "mysql", "service:db"}, "databases/db/mysql/all_databases.sql"},
		{"mysql, neither", New(MySQL, "", "", "standalone"),
			[]string{"rdb", "mysql", "service:standalone"}, "databases/standalone/mysql/all_databases.sql"},

		{"mariadb, project and service", New(MariaDB, "myapp", "db", "myapp-db-1"),
			[]string{"rdb", "mariadb", "project:myapp", "service:db"}, "databases/myapp/db/mariadb/all_databases.sql"},
		{"mariadb, project only", New(MariaDB, "myapp", "", "standalone"),
			[]string{"rdb", "mariadb", "project:myapp", "service:standalone"}, "databases/myapp/standalone/mariadb/all_databases.sql"},
		{"mariadb, service only", New(MariaDB, "", "db", "standalone"),
			[]string{"rdb", "mariadb", "service:db"}, "databases/db/mariadb/all_databases.sql"},
		{"mariadb, neither", New(MariaDB, "", "", "standalone"),
			[]string{"rdb", "mariadb", "service:standalone"}, "databases/standalone/mariadb/all_databases.sql"},

		{"partial dump", Identity{Kind: MySQL, Project: "myapp", Service: "db", Partial: true},
			[]string{"rdb", "mysql", "project:myapp", "service:db", "partial"}, "databases/myapp/db/mysql/all_databases.sql"},
		{"incomplete volume", Identity{Kind: Volume, Project: "myapp", Service: "app", Incomplete: true},
			[]string{"rdb", "volume", "project:myapp", "service:app", "incomplete"}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tags := tt.id.Tags()
			if !reflect.DeepEqual(tags, tt.wantTags) {
				t.Errorf("Tags() = %v, want %v", tags, tt.wantTags)
			}
			if tt.wantPath != "" {
				if got := tt.id.DumpPath(); got != tt.wantPath {
					t.Errorf("DumpPath() = %q, want %q", got, tt.wantPath)
				}
			}
			if got := Parse(tags); got != tt.id {
				t.Errorf("Parse(%v) = %+v, want %+v", tags, got, tt.id)
			}
		})
	}
}

// TestParse covers tags rdb did not write itself; the round trip above covers
// the ones it did.
func TestParse(t *testing.T) {
	tests := []struct {
		name string
		tags []string
		want Identity
	}{
		{"no tags", nil, Identity{}},
		{"no service or project", []string{"rdb", "mysql"}, Identity{Kind: MySQL}},
		{"no recognised kind", []string{"rdb", "volumes", "service:app"}, Identity{Service: "app"}},
		{"first kind wins", []string{"mysql", "postgres"}, Identity{Kind: MySQL}},
		{"first service wins", []string{"service:a", "service:b"}, Identity{Service: "a"}},
		{"first service wins even if empty", []string{"service:", "service:b"}, Identity{}},
		{"value containing colon is kept whole", []string{"service:db:primary"}, Identity{Service: "db:primary"}},
		{"empty value", []string{"project:"}, Identity{}},
		{"prefix without colon does not match", []string{"project"}, Identity{}},
		{"partial matches exactly", []string{"partially"}, Identity{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Parse(tt.tags); got != tt.want {
				t.Errorf("Parse(%v) = %+v, want %+v", tt.tags, got, tt.want)
			}
		})
	}
}

func TestIsDatabase(t *testing.T) {
	for kind, want := range map[Kind]bool{
		Postgres: true, MySQL: true, MariaDB: true, Volume: false, "": false,
	} {
		if got := kind.IsDatabase(); got != want {
			t.Errorf("Kind(%q).IsDatabase() = %v, want %v", kind, got, want)
		}
	}
}

func TestBelongsTo(t *testing.T) {
	tests := []struct {
		name                            string
		id                              Identity
		project, service, containerName string
		want                            bool
	}{
		{"same service", New(Volume, "myapp", "db", "myapp-db-1"), "myapp", "db", "myapp-db-1", true},
		{"recreated under another name", New(Volume, "myapp", "db", "myapp-db-1"), "myapp", "db", "myapp-db-2", true},
		{"no Compose service", New(Volume, "", "", "standalone"), "", "", "standalone", true},
		{"container name matches despite a service", New(Volume, "", "", "standalone"), "", "db", "standalone", true},
		{"no service tag", Identity{Kind: Volume}, "", "", "standalone", false},
		{"other project", New(Volume, "myapp", "db", "myapp-db-1"), "other", "db", "other-db-1", false},
		{"other service", New(Volume, "myapp", "db", "myapp-db-1"), "myapp", "app", "myapp-app-1", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.id.BelongsTo(tt.project, tt.service, tt.containerName); got != tt.want {
				t.Errorf("BelongsTo(%q, %q, %q) = %v, want %v", tt.project, tt.service, tt.containerName, got, tt.want)
			}
		})
	}
}
