package reconciler

// Version is the human-readable version string. The release helper at
// internal/cmd/release rewrites this declaration when cutting a release, then
// bumps it to the next "-devel" version after tagging.
//
// This module keeps its library at the package root rather than under pkg/, so
// the release tool's pkg/*/version.go auto-detection does not apply; release
// with: go run ./internal/cmd/release -file version.go reconciler/vX.Y.Z
const Version = "v0.0.0-devel"
