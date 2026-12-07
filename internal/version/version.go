// Package version holds build metadata for sagax binaries.
package version

// Version is overridden at build time with -ldflags.
var Version = "0.1.0"

// Commit is overridden at build time with -ldflags.
var Commit = "none"

// BuildDate is overridden at build time with -ldflags.
var BuildDate = "unknown"
