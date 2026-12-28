package schedules

import (
	"log/slog"
	"maps"
	"slices"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/logfile"
	"github.com/ashtonian/gitstead/internal/state"
)

// RotateLogs moves a background sync's output aside once it has grown past
// its bound. launchd and cron append to that file and never trim it, so the
// sync they run bounds it: current, the one its schedule names in
// scheduler.LogEnv (this run's, if it is one), the default file, which a
// schedule another tool installed without naming its file usually writes,
// and each one st records, installed before schedules named theirs.
func RotateLogs(st *state.State, current string, log *slog.Logger) {
	var paths []string
	add := func(p string) {
		if p != "" && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	add(current)
	add(config.DefaultScheduleLogPath())
	for _, name := range slices.Sorted(maps.Keys(st.Schedules)) {
		add(st.Schedules[name].LogPath)
	}
	for _, p := range paths {
		rotated, err := logfile.Rotate(p, logfile.MaxBytes)
		switch {
		case err != nil:
			log.Warn("rotating the background sync's log", "path", p, "error", err)
		case rotated:
			log.Info("rotated the background sync's log", "path", p, "older", logfile.Rotated(p))
		}
	}
}
