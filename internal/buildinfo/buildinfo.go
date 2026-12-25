// Package buildinfo identifies the revision that built the running binary.
package buildinfo

import "runtime/debug"

// commit can be set with -ldflags -X for builds without VCS metadata.
var commit string

func Commit() string {
	if commit != "" {
		return commit
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				return setting.Value
			}
		}
	}
	return "unknown"
}
