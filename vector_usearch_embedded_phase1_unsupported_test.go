//go:build (!windows && !linux && !darwin) || (!amd64 && !arm64)

package bluge

import "testing"

func embeddedTestLibrary(tb testing.TB) string {
	tb.Helper()
	tb.Skip("native USearch is unavailable on this platform")
	return ""
}
