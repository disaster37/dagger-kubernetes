package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestImageCacheGCUIHarness runs the Node stdlib image-cache GC harness. It
// transpiles and exercises the real ui/app/utils/imageCacheGC.ts, proving the
// tri-state dry-run override pointer semantics ('default' omits the dry_run
// key so the backend falls back to the configured value) and the headline
// renderings against the shipped helper (never a copy). It skips ONLY when
// Node or the installed UI dependencies are genuinely absent, and any harness
// assertion/compile failure fails the test.
func TestImageCacheGCUIHarness(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not available; skipping UI image-cache GC harness: %v", err)
	}
	dir := uiDir(t)
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "typescript")); err != nil {
		t.Skipf("UI dependencies not installed; run npm --prefix ui ci first: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "--experimental-vm-modules", "tests/image-cache-gc.mjs")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("image-cache GC harness failed: %v\n%s", err, out)
	}
	t.Logf("image-cache GC harness output:\n%s", out)
}
