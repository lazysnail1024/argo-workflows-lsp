// Package buildinfo holds the native identity stamped by the release builder.
// Unstamped contributor builds remain explicitly marked as development builds.
package buildinfo

import (
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
)

var (
	ServerVersion = "0.0.1-alpha.1+dev"
	SourceCommit  = ""
	Dirty         = "true"
	BuildMode     = "development"
)

func Commit() any {
	if SourceCommit == "" {
		return nil
	}
	return SourceCommit
}

func IsDirty() bool { return Dirty != "false" }

// GoVersion returns the Go toolchain version used to build this executable.
func GoVersion() string { return runtime.Version() }

// BuildTags reports the sorted Go build tags stamped into this executable.
func BuildTags() []string {
	tags := []string{}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "-tags" && setting.Value != "" {
				for raw := range strings.SplitSeq(setting.Value, ",") {
					if tag := strings.TrimSpace(raw); tag != "" && !slices.Contains(tags, tag) {
						tags = append(tags, tag)
					}
				}
			}
		}
	}
	slices.Sort(tags)
	return tags
}

// ToolkitVersion reports the dependency linked into this executable.
func ToolkitVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dependency := range info.Deps {
			if dependency.Path == "github.com/lazysnail1024/k8s-crd-toolkit" {
				if dependency.Replace != nil {
					return dependency.Replace.Version
				}
				return dependency.Version
			}
		}
	}
	return ""
}
