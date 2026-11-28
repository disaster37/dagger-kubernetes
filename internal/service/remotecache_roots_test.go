package service

import (
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// TestCacheRootsNormalizeIdentity proves telemetry's "<id>/<generation>" cache
// attribute lands on the same key as the bare Hello.CacheID.
func TestCacheRootsNormalizeIdentity(t *testing.T) {
	index, err := repository.OpenBboltCacheIndex(t.TempDir() + "/index.db")
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() { _ = index.Close() })
	svc := NewRemoteCacheService(index, nil, time.Hour, 0, 1, 0, time.Hour, nil, testLogger())

	svc.RecordCacheRoots("org-a", []CacheRootRef{
		{CacheID: "cache-abc/1", Number: 7, Recipe: "sha256:r7"},
		{CacheID: "cache-abc/1", Number: 8, Recipe: "sha256:r8"},
		{CacheID: "other/2", Number: 9, Recipe: "sha256:r9"},
	})
	roots := svc.cacheRoots("org-a", "cache-abc")
	if len(roots) != 2 || roots[0].Number != 7 || roots[1].Number != 8 {
		t.Fatalf("cacheRoots(org-a, cache-abc) = %+v, want roots 7 and 8", roots)
	}
	if got := svc.cacheRoots("org-a", "other"); len(got) != 1 || got[0].Number != 9 {
		t.Fatalf("cacheRoots(org-a, other) = %+v", got)
	}
	// A different namespace must not see the roots: the map is per-org.
	if got := svc.cacheRoots("org-b", "cache-abc"); len(got) != 0 {
		t.Fatalf("cacheRoots(org-b, cache-abc) = %+v, want empty (cross-org isolation)", got)
	}

	svc.forgetCacheRoots("org-a", "cache-abc/1", []uint64{7})
	if got := svc.cacheRoots("org-a", "cache-abc"); len(got) != 1 || got[0].Number != 8 {
		t.Fatalf("after forget = %+v, want only root 8", got)
	}
}

func TestRecipesForStoredDropsSkippedRoots(t *testing.T) {
	roots := []CacheRootRef{
		{Number: 1, Recipe: "sha256:r1"},
		{Number: 2, Recipe: "sha256:r2"},
		{Number: 3, Recipe: "sha256:r3"},
	}
	skipped := []domain.SkippedRoot{{Number: 2, Reason: "not found"}}
	got := recipesForStored(roots, skipped)
	if len(got) != 2 || got[0] != "sha256:r1" || got[1] != "sha256:r3" {
		t.Fatalf("recipesForStored = %v, want [r1 r3]", got)
	}
	if got := recipesForStored(roots, nil); len(got) != 3 {
		t.Fatalf("recipesForStored(no skips) = %v, want all three", got)
	}
	if got := recipesForStored(roots, []domain.SkippedRoot{{Number: 1}, {Number: 2}, {Number: 3}}); len(got) != 0 {
		t.Fatalf("recipesForStored(all skipped) = %v, want empty", got)
	}
}

func TestCacheIdentity(t *testing.T) {
	tests := map[string]string{
		"":              "",
		"plain":         "plain",
		"id/generation": "id",
		"id/":           "id",
	}
	for in, want := range tests {
		if got := cacheIdentity(in); got != want {
			t.Errorf("cacheIdentity(%q) = %q, want %q", in, got, want)
		}
	}
}
