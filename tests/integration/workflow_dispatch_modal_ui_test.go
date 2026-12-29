package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestWorkflowDispatchModalUIHarness runs the headless-browser regression
// harness for the /workflows "Dispatch workflow" dialog. The harness drives the
// generated SPA (ui/.output/public) with every /api/v1 call intercepted, and
// proves the dialog itself renders the Project/Workflow/ref/Run/Cancel controls
// (UModal's default slot is Reka's DialogTrigger, so content must live in
// #body/#footer), that Run stays inert until the form is valid, and that
// Cancel/Escape dismiss without issuing any dispatch request.
//
// It skips ONLY when Node or the installed UI dependencies are genuinely
// absent; the harness itself reports SKIP (exit 0) when Playwright, a Chromium
// build or the generated bundle is missing, so a machine without a browser is
// not a failure. Any harness assertion failure fails the test.
func TestWorkflowDispatchModalUIHarness(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not available; skipping workflow dispatch modal harness: %v", err)
	}
	dir := uiDir(t)
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "typescript")); err != nil {
		t.Skipf("UI dependencies not installed; run npm --prefix ui ci first: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "--experimental-vm-modules", "tests/workflow-dispatch-modal.mjs")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("workflow dispatch modal harness failed: %v\n%s", err, out)
	}
	t.Logf("workflow dispatch modal harness output:\n%s", out)
}
