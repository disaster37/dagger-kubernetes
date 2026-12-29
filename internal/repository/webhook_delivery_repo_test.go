package repository

import (
	"context"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// newDeliveryRepoTestStore returns a delivery repo on a live Raft store.
func newDeliveryRepoTestStore(t *testing.T) *WebhookDeliveryRepo {
	t.Helper()
	return NewWebhookDeliveryRepo(newTestRaftStore(t))
}

func TestWebhookDeliveryRepoPutIfAbsent(t *testing.T) {
	ctx := context.Background()
	repo := newDeliveryRepoTestStore(t)
	now := time.Now().UTC()
	rec := &domain.WebhookDelivery{
		Provider: string(domain.ForgeGitHub), SourceID: "src-1", DeliveryID: "d-1",
		OrgID: "acme", State: domain.WebhookStateReceived, Attempts: 1,
		ReceivedAt: now, UpdatedAt: now,
	}
	stored, err := repo.PutIfAbsent(ctx, rec)
	if err != nil || !stored {
		t.Fatalf("first PutIfAbsent = %v, %v; want stored", stored, err)
	}
	// A second insert with the same key is a no-op that reports false.
	stored, err = repo.PutIfAbsent(ctx, rec)
	if err != nil {
		t.Fatalf("second PutIfAbsent: %v", err)
	}
	if stored {
		t.Fatal("a duplicate delivery key must not be stored")
	}
	got, err := repo.Get(ctx, string(domain.ForgeGitHub), "src-1", "d-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != domain.WebhookStateReceived || got.Attempts != 1 {
		t.Fatalf("stored record = %+v", got)
	}
}

func TestWebhookDeliveryRepoPutIfAbsentValidates(t *testing.T) {
	ctx := context.Background()
	repo := newDeliveryRepoTestStore(t)
	cases := map[string]*domain.WebhookDelivery{
		"nil":       nil,
		"no id":     {Provider: "github", SourceID: "src-1"},
		"no source": {Provider: "github", DeliveryID: "d-1"},
	}
	for name, rec := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := repo.PutIfAbsent(ctx, rec); err == nil {
				t.Fatal("invalid record must be rejected")
			}
		})
	}
}

func TestWebhookDeliveryRepoGetMissing(t *testing.T) {
	if _, err := mustDeliveryRepo(t).Get(context.Background(), "github", "src-1", "missing"); err == nil {
		t.Fatal("a missing delivery must return an error")
	}
}

func TestWebhookDeliveryRepoCAS(t *testing.T) {
	ctx := context.Background()
	repo := newDeliveryRepoTestStore(t)
	now := time.Now().UTC()
	if _, err := repo.PutIfAbsent(ctx, &domain.WebhookDelivery{
		Provider: "github", SourceID: "src-1", DeliveryID: "d-1", OrgID: "acme",
		State: domain.WebhookStateReceived, Attempts: 1, ReceivedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Wrong expected state: not applied, the record is returned unchanged.
	applied, current, err := repo.CAS(ctx, "github", "src-1", "d-1", &domain.WebhookDeliveryTransition{
		ExpectedState: domain.WebhookStateDispatched, ToState: domain.WebhookStateFailed, At: now,
	})
	if err != nil {
		t.Fatalf("CAS: %v", err)
	}
	if applied {
		t.Fatal("CAS must not apply on a state mismatch")
	}
	if current == nil || current.State != domain.WebhookStateReceived {
		t.Fatalf("current = %+v, want the unchanged received record", current)
	}

	// Matching expected state: applied atomically, attempts updated.
	applied, current, err = repo.CAS(ctx, "github", "src-1", "d-1", &domain.WebhookDeliveryTransition{
		ExpectedState: domain.WebhookStateReceived, ToState: domain.WebhookStateDispatched,
		Attempts: 2, Result: "checks", At: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CAS: %v", err)
	}
	if !applied || current == nil || current.State != domain.WebhookStateDispatched || current.Attempts != 2 {
		t.Fatalf("applied=%v current=%+v", applied, current)
	}
	got, err := repo.Get(ctx, "github", "src-1", "d-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != domain.WebhookStateDispatched || got.Result != "checks" {
		t.Fatalf("persisted record = %+v", got)
	}
}

func TestWebhookDeliveryRepoCASAbsent(t *testing.T) {
	applied, current, err := mustDeliveryRepo(t).CAS(context.Background(), "github", "src-1", "absent", &domain.WebhookDeliveryTransition{
		ExpectedState: domain.WebhookStateReceived, ToState: domain.WebhookStateDispatched, At: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("CAS: %v", err)
	}
	if applied || current != nil {
		t.Fatalf("applied=%v current=%+v for an absent delivery", applied, current)
	}
}

func TestWebhookDeliveryRepoDeleteExpired(t *testing.T) {
	ctx := context.Background()
	repo := newDeliveryRepoTestStore(t)
	now := time.Now().UTC()
	old := now.Add(-100 * time.Hour)
	seed := []*domain.WebhookDelivery{
		{Provider: "github", SourceID: "src-1", DeliveryID: "old-terminal", State: domain.WebhookStateDispatched, Attempts: 1, ReceivedAt: old, UpdatedAt: old},
		{Provider: "github", SourceID: "src-1", DeliveryID: "old-failed", State: domain.WebhookStateFailed, Attempts: 1, ReceivedAt: old, UpdatedAt: old},
		{Provider: "github", SourceID: "src-1", DeliveryID: "new-terminal", State: domain.WebhookStateDispatched, Attempts: 1, ReceivedAt: now, UpdatedAt: now},
	}
	for _, rec := range seed {
		if _, err := repo.PutIfAbsent(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := repo.DeleteExpired(ctx, now, 72*time.Hour)
	if err != nil {
		t.Fatalf("DeleteExpired: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (only the old terminal record)", removed)
	}
	if _, err := repo.Get(ctx, "github", "src-1", "old-terminal"); err == nil {
		t.Fatal("the expired terminal delivery must be gone")
	}
	// Non-terminal records are never removed, however old they are.
	if _, err := repo.Get(ctx, "github", "src-1", "old-failed"); err != nil {
		t.Fatalf("a non-terminal delivery must be kept: %v", err)
	}
	if _, err := repo.Get(ctx, "github", "src-1", "new-terminal"); err != nil {
		t.Fatalf("a fresh terminal delivery must be kept: %v", err)
	}
}

func TestWebhookDeliveryTerminal(t *testing.T) {
	cases := map[string]bool{
		domain.WebhookStateReceived:        false,
		domain.WebhookStateFailed:          false,
		domain.WebhookStateDispatched:      true,
		domain.WebhookStateIgnored:         true,
		domain.WebhookStateFailedPermanent: true,
	}
	for state, want := range cases {
		if got := (&domain.WebhookDelivery{State: state}).Terminal(); got != want {
			t.Errorf("Terminal(%q) = %v, want %v", state, got, want)
		}
	}
}

// mustDeliveryRepo returns a delivery repo on a fresh test store.
func mustDeliveryRepo(t *testing.T) *WebhookDeliveryRepo {
	t.Helper()
	repo := newDeliveryRepoTestStore(t)
	return repo
}
