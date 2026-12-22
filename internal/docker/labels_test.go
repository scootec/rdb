package docker

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseLabels(t *testing.T) {
	tests := []struct {
		name     string
		labels   map[string]string
		want     BackupConfig // LabelProblems and the timeouts are not compared
		problems []string     // substrings, one per problem
	}{
		{
			name:   "everything enabled",
			labels: map[string]string{"rdb.volumes": "true", "rdb.postgres": "1", "rdb.mysql": "yes", "rdb.mariadb": " ON ", "rdb.volumes.stop-during-backup": "TRUE"},
			want:   BackupConfig{VolumesEnabled: true, PostgresEnabled: true, MySQLEnabled: true, MariaDBEnabled: true, VolumeStopDuringBackup: true},
		},
		{
			name:   "options",
			labels: map[string]string{"rdb.volumes": "true", "rdb.volumes.include": "/a, /b", "rdb.volumes.exclude": "/c", "rdb.pre-backup": " x ", "rdb.post-backup": "y"},
			want:   BackupConfig{VolumesEnabled: true, VolumesInclude: []string{"/a", "/b"}, VolumesExclude: []string{"/c"}, PreBackupCmd: "x", PostBackupCmd: "y"},
		},
		{
			name:     "unknown labels, valid backup kept",
			labels:   map[string]string{"rdb.postgress": "true", "rdb.Volumes": "true", "rdb.mysql": "true", "other.label": "x"},
			want:     BackupConfig{MySQLEnabled: true},
			problems: []string{"rdb.Volumes", "rdb.postgress"},
		},
		{
			name:     "unrecognised booleans, valid backup kept",
			labels:   map[string]string{"rdb.volumes": "treu", "rdb.volumes.stop-during-backup": "", "rdb.mysql": "true"},
			want:     BackupConfig{MySQLEnabled: true},
			problems: []string{`rdb.volumes has an invalid value "treu"`, `stop-during-backup has an invalid value ""`},
		},
		{name: "opted out", labels: map[string]string{"rdb.volumes": "false", "rdb.postgres": "no", "rdb.mysql": "off", "rdb.mariadb": "0"}, want: BackupConfig{OptedOut: true}},
		{
			name:   "opted out with leftover options",
			labels: map[string]string{"rdb.volumes": "false", "rdb.volumes.include": "/a"},
			want:   BackupConfig{OptedOut: true, VolumesInclude: []string{"/a"}},
		},
		{name: "one of two enabled", labels: map[string]string{"rdb.volumes": "false", "rdb.mysql": "true"}, want: BackupConfig{MySQLEnabled: true}},
		{
			name:     "options without a backup",
			labels:   map[string]string{"rdb.volumes.include": "/a"},
			want:     BackupConfig{VolumesInclude: []string{"/a"}},
			problems: []string{"enable no backup"},
		},
		{name: "a typo is not an opt-out", labels: map[string]string{"rdb.volumes": "false", "rdb.postgress": "true"}, problems: []string{"rdb.postgress"}},
		{name: "scripts only", labels: map[string]string{"rdb.pre-backup": "x"}, want: BackupConfig{PreBackupCmd: "x"}},
		{name: "scripts with backups off still run", labels: map[string]string{"rdb.post-backup": "x", "rdb.volumes": "false"}, want: BackupConfig{PostBackupCmd: "x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseLabels(tt.labels)
			if len(got.LabelProblems) != len(tt.problems) {
				t.Fatalf("problems = %q, want %d", got.LabelProblems, len(tt.problems))
			}
			for i, want := range tt.problems {
				if !strings.Contains(got.LabelProblems[i], want) {
					t.Errorf("problem %d = %q, want it to contain %q", i, got.LabelProblems[i], want)
				}
			}
			got.LabelProblems = nil
			got.PreBackupTimeout, got.PostBackupTimeout = 0, 0
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseLabels() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
