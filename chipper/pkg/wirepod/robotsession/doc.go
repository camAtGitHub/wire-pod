// Package robotsession owns durable per-ESN Vector gRPC sessions for chipper.
//
// One Session holds a single *vector.Vector channel per robot. Callers obtain
// sessions from a Registry (typically robotsession.Default) instead of calling
// vector.New themselves.
//
// Dependency: this package requires the VI-patched vector-go-sdk Close() method
// (VectorIntelligence/shared/patches/add-sdk-close.py applied to a local pin
// under chipper/third_party/vector-go-sdk with a go.mod replace). Upstream
// fforchino/vector-go-sdk does not expose Close(); without the patch, builds
// fail when calling vector.Close().
package robotsession
