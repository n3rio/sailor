// Package buildinfo exposes the sailor version.
package buildinfo

import "runtime/debug"

// Version is set at build time with
//
//	-ldflags "-X github.com/n3rio/sailor/internal/buildinfo.Version=v0.1.0"
//
// When unset it falls back to the module version recorded by the Go
// toolchain, then to "dev".
var Version = ""

// String returns the effective version.
func String() string {
	if Version != "" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}
