//go:build race

package handler

// raceBuildEnabled reports whether the test binary was built with -race. The
// memory soak is skipped under race: the detector multiplies allocation cost
// and distorts heap measurements, while the permit-bound concurrency tests
// (TestTraceViewSemaphore*) run under race and prove the bound itself.
const raceBuildEnabled = true
