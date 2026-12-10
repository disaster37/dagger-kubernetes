package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestSpanTreeUIRegressionHarness runs the Node stdlib span-tree harness. It
// transpiles and exercises the real ui/app/utils/spanTree.ts, proving the
// dagger.io/ui.encapsulate and duration contracts of issue #87 against the
// shipped helper (never a copy). It skips ONLY when Node or the installed UI
// dependencies are genuinely absent, and any harness assertion/compile failure
// fails the test.
func TestSpanTreeUIRegressionHarness(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not available; skipping UI span-tree harness: %v", err)
	}
	dir := uiDir(t)
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "typescript")); err != nil {
		t.Skipf("UI dependencies not installed; run npm --prefix ui ci first: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "--experimental-vm-modules", "tests/span-tree.mjs")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("span-tree harness failed: %v\n%s", err, out)
	}
	t.Logf("span-tree harness output:\n%s", out)
}
