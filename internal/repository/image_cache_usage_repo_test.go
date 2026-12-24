package repository

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

func TestRaftStoreImageCacheUsagePutGetDelete(t *testing.T) {
	store := newTestRaftStore(t)
	ctx := context.Background()

	// Missing record -> ErrNotFound.
	if _, err := store.GetUsage(ctx, "docker-io", "library/alpine", "3.20"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetUsage missing err = %v, want ErrNotFound", err)
	}

	now := time.Now().UTC()
	entry := &domain.ImageCacheUsageEntry{
		MirrorID:       "docker-io",
		Repository:     "library/alpine",
		Tag:            "3.20",
		Digest:         "sha256:abc",
		FirstSeenAt:    now,
		LastSeenAt:     now,
		LastActivityAt: now,
	}
	if err := store.PutUsage(ctx, entry); err != nil {
		t.Fatalf("PutUsage: %v", err)
	}

	got, err := store.GetUsage(ctx, "docker-io", "library/alpine", "3.20")
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if got.Digest != "sha256:abc" || !got.FirstSeenAt.Equal(now) || !got.LastActivityAt.Equal(now) {
		t.Fatalf("GetUsage = %+v, want the written entry", got)
	}

	// Update in place.
	entry.Digest = "sha256:def"
	entry.LastActivityAt = now.Add(time.Hour)
	if err := store.PutUsage(ctx, entry); err != nil {
		t.Fatalf("PutUsage update: %v", err)
	}
	got, err = store.GetUsage(ctx, "docker-io", "library/alpine", "3.20")
	if err != nil {
		t.Fatalf("GetUsage after update: %v", err)
	}
	if got.Digest != "sha256:def" || !got.LastActivityAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("GetUsage after update = %+v, want the updated entry", got)
	}

	// Delete is idempotent.
	if err := store.DeleteUsage(ctx, "docker-io", "library/alpine", "3.20"); err != nil {
		t.Fatalf("DeleteUsage: %v", err)
	}
	if err := store.DeleteUsage(ctx, "docker-io", "library/alpine", "3.20"); err != nil {
		t.Fatalf("DeleteUsage again must be a no-op: %v", err)
	}
	if _, err := store.GetUsage(ctx, "docker-io", "library/alpine", "3.20"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetUsage after delete err = %v, want ErrNotFound", err)
	}

	// Validation.
	if err := store.PutUsage(ctx, nil); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("PutUsage(nil) err = %v, want ErrValidation", err)
	}
	if err := store.PutUsage(ctx, &domain.ImageCacheUsageEntry{MirrorID: "docker-io"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("PutUsage(incomplete) err = %v, want ErrValidation", err)
	}
	// NUL in any key component would collide distinct ImageCacheUsageKey
	// triples; the write must be rejected.
	for _, e := range []*domain.ImageCacheUsageEntry{
		{MirrorID: "a\x00b", Repository: "r", Tag: "t"},
		{MirrorID: "m", Repository: "r\x00t", Tag: "t"},
		{MirrorID: "m", Repository: "r", Tag: "t\x00x"},
	} {
		if err := store.PutUsage(ctx, e); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("PutUsage(%+v) err = %v, want ErrValidation", e, err)
		}
	}
}

func TestRaftStoreImageCacheUsageListByMirror(t *testing.T) {
	store := newTestRaftStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	entries := []*domain.ImageCacheUsageEntry{
		{MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20", LastActivityAt: now},
		{MirrorID: "docker-io", Repository: "library/busybox", Tag: "latest", LastActivityAt: now},
		{MirrorID: "ghcr-io", Repository: "owner/app", Tag: "v1", LastActivityAt: now},
	}
	for _, e := range entries {
		if err := store.PutUsage(ctx, e); err != nil {
			t.Fatalf("PutUsage: %v", err)
		}
	}

	all, err := store.ListUsage(ctx, "")
	if err != nil {
		t.Fatalf("ListUsage: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("ListUsage all = %d, want 3", len(all))
	}

	docker, err := store.ListUsage(ctx, "docker-io")
	if err != nil {
		t.Fatalf("ListUsage docker-io: %v", err)
	}
	if len(docker) != 2 {
		t.Fatalf("ListUsage docker-io = %d, want 2", len(docker))
	}
	for _, e := range docker {
		if e.MirrorID != "docker-io" {
			t.Fatalf("ListUsage docker-io returned %+v", e)
		}
	}

	empty, err := store.ListUsage(ctx, "unknown")
	if err != nil {
		t.Fatalf("ListUsage unknown: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("ListUsage unknown = %d, want 0", len(empty))
	}
}

func TestRaftStoreImageCacheUsageStats(t *testing.T) {
	store := newTestRaftStore(t)
	ctx := context.Background()

	count, oldest, err := store.UsageStats(ctx)
	if err != nil {
		t.Fatalf("UsageStats: %v", err)
	}
	if count != 0 || !oldest.IsZero() {
		t.Fatalf("UsageStats empty = (%d, %v), want (0, zero)", count, oldest)
	}

	now := time.Now().UTC()
	old := now.Add(-48 * time.Hour)
	for _, e := range []*domain.ImageCacheUsageEntry{
		{MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20", LastActivityAt: now},
		{MirrorID: "docker-io", Repository: "library/busybox", Tag: "latest", LastActivityAt: old},
	} {
		if err := store.PutUsage(ctx, e); err != nil {
			t.Fatalf("PutUsage: %v", err)
		}
	}

	count, oldest, err = store.UsageStats(ctx)
	if err != nil {
		t.Fatalf("UsageStats: %v", err)
	}
	if count != 2 {
		t.Fatalf("UsageStats count = %d, want 2", count)
	}
	if !oldest.Equal(old) {
		t.Fatalf("UsageStats oldest = %v, want %v", oldest, old)
	}
}

func TestFSMImageCacheUsageSnapshotRestore(t *testing.T) {
	f := newTestFSM(t)
	now := time.Now().UTC()
	applyCmd(t, f, kindPutImageCacheUsage, cmdPutImageCacheUsage{Entry: domain.ImageCacheUsageEntry{
		MirrorID:       "docker-io",
		Repository:     "library/alpine",
		Tag:            "3.20",
		Digest:         "sha256:abc",
		FirstSeenAt:    now,
		LastSeenAt:     now,
		LastActivityAt: now,
	}})
	applyCmd(t, f, kindPutImageCacheUsage, cmdPutImageCacheUsage{Entry: domain.ImageCacheUsageEntry{
		MirrorID:       "docker-io",
		Repository:     "library/gone",
		Tag:            "old",
		LastActivityAt: now,
	}})
	applyCmd(t, f, kindDeleteImageCacheUsage, cmdDeleteImageCacheUsage{
		MirrorID:   "docker-io",
		Repository: "library/gone",
		Tag:        "old",
	})

	snap, err := f.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	sink := &memSink{}
	if err := snap.Persist(sink); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	snap.Release()

	restored := NewFSM()
	if err := restored.Restore(io.NopCloser(bytes.NewReader(sink.Bytes()))); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	got, err := restored.readImageCacheUsage(domain.ImageCacheUsageKey("docker-io", "library/alpine", "3.20"))
	if err != nil {
		t.Fatalf("readImageCacheUsage after restore: %v", err)
	}
	if got.Digest != "sha256:abc" || !got.LastActivityAt.Equal(now) {
		t.Fatalf("restored entry = %+v, want the snapshotted record", got)
	}
	if _, err := restored.readImageCacheUsage(domain.ImageCacheUsageKey("docker-io", "library/gone", "old")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted record should not survive restore: %v", err)
	}
	count, oldest := restored.imageCacheUsageStats()
	if count != 1 || !oldest.Equal(now) {
		t.Fatalf("imageCacheUsageStats after restore = (%d, %v), want (1, %v)", count, oldest, now)
	}
}

func TestImageCacheUsageKeyFormat(t *testing.T) {
	key := domain.ImageCacheUsageKey("docker-io", "library/alpine", "3.20")
	want := "docker-io\x00library/alpine\x003.20"
	if key != want {
		t.Fatalf("ImageCacheUsageKey = %q, want %q", key, want)
	}
	// Distinct valid triples (no NUL in any component, which registry names
	// and mirror IDs cannot contain) must never collide: splitting the key on
	// NUL always recovers exactly the three components.
	if domain.ImageCacheUsageKey("ab", "c", "d") == domain.ImageCacheUsageKey("a", "bc", "d") {
		t.Fatal("ImageCacheUsageKey must be unambiguous for valid inputs")
	}
}
