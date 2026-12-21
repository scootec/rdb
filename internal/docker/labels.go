package docker

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

const labelPrefix = "rdb."

// DefaultHookTimeout bounds a pre/post-backup script when no
// rdb.{pre,post}-backup.timeout label is set.
const DefaultHookTimeout = 15 * time.Minute

// enableLabels are the labels that each enable one kind of backup.
var enableLabels = []string{"rdb.volumes", "rdb.postgres", "rdb.mysql", "rdb.mariadb"}

// optionLabels are the other labels rdb knows.
var optionLabels = []string{
	"rdb.volumes.include", "rdb.volumes.exclude", "rdb.volumes.stop-during-backup",
	"rdb.pre-backup", "rdb.pre-backup.timeout", "rdb.post-backup", "rdb.post-backup.timeout",
}

// BackupConfig is what a container's rdb labels ask for.
type BackupConfig struct {
	VolumesEnabled         bool
	VolumesInclude         []string
	VolumesExclude         []string
	VolumeStopDuringBackup bool

	PostgresEnabled bool
	MySQLEnabled    bool
	MariaDBEnabled  bool

	// Backup script hooks, run inside the container via `sh -c`
	PreBackupCmd      string
	PreBackupTimeout  time.Duration
	PostBackupCmd     string
	PostBackupTimeout time.Duration

	// OptedOut is set for a container whose backup labels are all explicitly
	// false: it is left out on purpose.
	OptedOut bool

	// LabelProblems describes mistakes in the labels that mean something is
	// not backed up although someone meant it to be. The rest of the
	// configuration is still valid.
	LabelProblems []string
}

// parseLabels reads the backup configuration from a container's labels.
func parseLabels(labels map[string]string) BackupConfig {
	var cfg BackupConfig

	known := map[string]bool{}
	for _, key := range append(append([]string(nil), enableLabels...), optionLabels...) {
		known[key] = true
	}
	for key := range labels {
		if strings.HasPrefix(key, labelPrefix) && !known[key] {
			cfg.LabelProblems = append(cfg.LabelProblems, fmt.Sprintf("unknown label %s (check its spelling)", key))
		}
	}
	sort.Strings(cfg.LabelProblems)

	boolean := func(key string) bool {
		value, ok := labels[key]
		if !ok {
			return false
		}
		b, err := parseBool(value)
		if err != nil {
			cfg.LabelProblems = append(cfg.LabelProblems, fmt.Sprintf("label %s has an invalid value %q (use \"true\" or \"false\")", key, value))
		}
		return b
	}
	cfg.VolumesEnabled = boolean("rdb.volumes")
	cfg.VolumeStopDuringBackup = boolean("rdb.volumes.stop-during-backup")
	cfg.PostgresEnabled = boolean("rdb.postgres")
	cfg.MySQLEnabled = boolean("rdb.mysql")
	cfg.MariaDBEnabled = boolean("rdb.mariadb")

	cfg.VolumesInclude = splitComma(labels["rdb.volumes.include"])
	cfg.VolumesExclude = splitComma(labels["rdb.volumes.exclude"])
	cfg.PreBackupCmd = strings.TrimSpace(labels["rdb.pre-backup"])
	cfg.PreBackupTimeout = labelDuration(labels, "rdb.pre-backup.timeout", DefaultHookTimeout)
	cfg.PostBackupCmd = strings.TrimSpace(labels["rdb.post-backup"])
	cfg.PostBackupTimeout = labelDuration(labels, "rdb.post-backup.timeout", DefaultHookTimeout)

	// Scripts alone are a valid configuration: they run on the backup
	// schedule. With any other problem this one would only repeat it.
	enabled := cfg.VolumesEnabled || cfg.PostgresEnabled || cfg.MySQLEnabled || cfg.MariaDBEnabled ||
		cfg.PreBackupCmd != "" || cfg.PostBackupCmd != ""
	if !enabled && len(cfg.LabelProblems) == 0 {
		for _, key := range enableLabels {
			if _, ok := labels[key]; ok {
				// It is valid and not true.
				cfg.OptedOut = true
			}
		}
		if !cfg.OptedOut {
			cfg.LabelProblems = append(cfg.LabelProblems, fmt.Sprintf(
				"its rdb labels enable no backup (set one of %s to \"true\", or to \"false\" to leave the container out)",
				strings.Join(enableLabels, ", ")))
		}
	}
	return cfg
}

func hasRDBLabel(labels map[string]string) bool {
	for k := range labels {
		if strings.HasPrefix(k, labelPrefix) {
			return true
		}
	}
	return false
}

// parseBool accepts the same values as rdb's boolean environment variables.
func parseBool(s string) (bool, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "yes", "on":
		return true, nil
	case "no", "off":
		return false, nil
	}
	return strconv.ParseBool(s)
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
