//go:build !race

package handler

// raceBuildEnabled reports whether the test binary was built with -race. See
// race_enabled_test.go.
const raceBuildEnabled = false
