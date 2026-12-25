package gmailmcp

import (
	"runtime/debug"
	"strings"
	"sync"
)

// clientVersion is the clientInfo version sent with every call.
var clientVersion = sync.OnceValue(func() string { return buildVersion(debug.ReadBuildInfo()) })

// buildVersion returns the release build's -X main.version value, else the
// module version of a `go install`, else "dev".
func buildVersion(info *debug.BuildInfo, ok bool) string {
	if !ok || info == nil {
		return "dev"
	}
	for _, setting := range info.Settings {
		if setting.Key != "-ldflags" {
			continue
		}
		for _, field := range strings.Fields(setting.Value) {
			if version, found := strings.CutPrefix(field, "main.version="); found && version != "" {
				return version
			}
		}
	}
	if version := info.Main.Version; version != "" && version != "(devel)" {
		return strings.TrimPrefix(version, "v")
	}
	return "dev"
}
