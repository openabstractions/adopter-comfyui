package main

import (
	"testing"
	"time"
)

// testWait is how long a test waits for an event it expects. It is the time
// left before the test's own deadline, less a tenth of it (at most 30
// seconds), so the test reports its own failure before go test's timeout
// panic. A test run without a deadline waits ten minutes.
func testWait(t *testing.T) time.Duration {
	t.Helper()
	deadline, ok := t.Deadline()
	if !ok {
		return 10 * time.Minute
	}
	left := time.Until(deadline)
	return left - min(left/10, 30*time.Second)
}
