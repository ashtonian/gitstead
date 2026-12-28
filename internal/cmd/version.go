package cmd

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"
)

// VersionCmd prints version information.
type VersionCmd struct {
	Version string `kong:"-"` // injected, not a flag
}

func (v *VersionCmd) Run(ctx context.Context, rt *Runtime) error {
	fmt.Fprintln(rt.Out, "gitstead "+rt.VersionStr)
	err := rt.finish(map[string]string{"version": rt.VersionStr}, nil)
	return err
}

// Version is gitstead's version as `gitstead version` prints it. A release's
// comes from the build flags GoReleaser sets; any other build's from what the
// Go toolchain recorded: the module version `go install ...@v0.1.0` built,
// and a checkout's commit and its time.
func Version(version, commit, date string, info *debug.BuildInfo) string {
	if version == "dev" && info != nil {
		v := info.Main.Version
		if v != "" && v != "(devel)" {
			version = strings.TrimPrefix(v, "v")
		}
		for _, s := range info.Settings {
			switch {
			case s.Key == "vcs.revision" && commit == "none":
				commit = s.Value
			case s.Key == "vcs.time" && date == "unknown":
				date = s.Value
			}
		}
	}
	if commit == "none" && date == "unknown" {
		return version
	}
	described := fmt.Sprintf("%s (%s, built %s)", version, commit, date)
	return described
}
