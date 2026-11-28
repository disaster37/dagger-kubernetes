package service

import (
	"testing"
	"time"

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

	svc.RecordCacheRoots([]CacheRootRef{
		{CacheID: "cache-abc/1", Number: 7, Recipe: "sha256:r7"},
		{CacheID: "cache-abc/1", Number: 8, Recipe: "sha256:r8"},
		{CacheID: "other/2", Number: 9, Recipe: "sha256:r9"},
	})
	roots := svc.cacheRoots("cache-abc")
	if len(roots) != 2 || roots[0].Number != 7 || roots[1].Number != 8 {
		t.Fatalf("cacheRoots(cache-abc) = %+v, want roots 7 and 8", roots)
	}
	if got := svc.cacheRoots("other"); len(got) != 1 || got[0].Number != 9 {
		t.Fatalf("cacheRoots(other) = %+v", got)
	}

	svc.forgetCacheRoots("cache-abc/1", []uint64{7})
	if got := svc.cacheRoots("cache-abc"); len(got) != 1 || got[0].Number != 8 {
		t.Fatalf("after forget = %+v, want only root 8", got)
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
