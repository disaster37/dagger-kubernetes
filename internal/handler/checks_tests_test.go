package handler

import (
	"context"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// TestSanitizeCheckRunForAPI proves the REST boundary normalizes CLI-derived
// styling even for rows persisted before ingestion stripped it (the live
// beta.28 rows). GraphQL applies the same normalization on read.
func TestSanitizeCheckRunForAPI(t *testing.T) {
	const styled = "\x1b[1mName\x1b[0m"
	record := &domain.CheckRunRecord{
		Error: "\x1b[31mcheck failed\x1b[0m",
		Checks: []domain.CheckItem{{
			Name:    styled,
			Summary: "\x1b[2msummary\x1b[0m",
			Filters: map[string]string{"MODULE": "\x1b[32mgo\x1b[0m", "EMPTY": "\x1b[0m"},
		}},
		Artifacts: []domain.ArtifactRef{{
			Kind:    "go",
			Name:    styled,
			Link:    "\x1b[34mdag://x\x1b[0m",
			Filters: map[string]string{"MODULE": "\x1b[32mgo\x1b[0m"},
		}},
	}
	sanitizeCheckRunForAPI(record)
	if record.Error != "check failed" {
		t.Fatalf("error = %q", record.Error)
	}
	if record.Checks[0].Name != "Name" || record.Checks[0].Summary != "summary" {
		t.Fatalf("check = %+v", record.Checks[0])
	}
	if got := record.Checks[0].Filters["MODULE"]; got != "go" {
		t.Fatalf("MODULE filter = %q", got)
	}
	if _, ok := record.Checks[0].Filters["EMPTY"]; ok {
		t.Fatalf("emptied filter must be dropped: %+v", record.Checks[0].Filters)
	}
	if record.Artifacts[0].Name != "Name" || record.Artifacts[0].Link != "dag://x" {
		t.Fatalf("artifact = %+v", record.Artifacts[0])
	}
	if got := record.Artifacts[0].Filters["MODULE"]; got != "go" {
		t.Fatalf("artifact MODULE filter = %q", got)
	}

	// Nil inputs are no-ops (handlers call this for optional results).
	sanitizeCheckRunForAPI(nil)
	plain := &domain.CheckRunRecord{Checks: []domain.CheckItem{{Name: "build"}}}
	sanitizeCheckRunForAPI(plain)
	if plain.Checks[0].Name != "build" || plain.Checks[0].Filters != nil {
		t.Fatalf("plain record changed: %+v", plain.Checks[0])
	}
}

// TestEnrichCheckTests covers the read-time per-test enrichment: each check
// item is annotated from its own trace, missing traces and empty trace IDs are
// tolerated, and a nil trace repository is a no-op.
func TestEnrichCheckTests(t *testing.T) {
	env := newTestEnv(t)
	trace := &domain.TraceInfo{TraceID: "tr-1", RootSpan: &domain.SpanNode{
		SpanID: "root", Name: "go test",
		Children: []*domain.SpanNode{{
			SpanID:     "t1",
			Attributes: map[string]string{"test.case.name": "TestGet", "test.case.result.status": "pass"},
		}},
	}}
	env.server.traces = &stubTraceRepo{trace: trace}

	record := &domain.CheckRunRecord{Checks: []domain.CheckItem{
		{Name: "go", TraceID: "tr-1"},
		{Name: "load"},
	}}
	env.server.enrichCheckTests(context.Background(), record)
	if len(record.Checks[0].Tests) != 1 || record.Checks[0].Tests[0].Name != "TestGet" {
		t.Fatalf("check tests = %+v, want TestGet", record.Checks[0].Tests)
	}
	if len(record.Checks[1].Tests) != 0 {
		t.Fatalf("check without a trace must have no tests: %+v", record.Checks[1].Tests)
	}

	// A trace that cannot be read is skipped, not an error.
	env.server.traces = &stubTraceRepo{err: domain.ErrNotFound}
	failing := &domain.CheckRunRecord{Checks: []domain.CheckItem{{Name: "go", TraceID: "gone"}}}
	env.server.enrichCheckTests(context.Background(), failing)
	if len(failing.Checks[0].Tests) != 0 {
		t.Fatalf("missing trace must yield no tests: %+v", failing.Checks[0].Tests)
	}

	// nil records / nil repo are no-ops.
	env.server.enrichCheckTests(context.Background(), nil)
	env.server.traces = nil
	env.server.enrichCheckTests(context.Background(), record)
}
