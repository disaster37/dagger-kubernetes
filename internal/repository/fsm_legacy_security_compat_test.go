package repository

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// Legacy security compatibility fixtures built from the pre-reintegration
// security changeset: the security kinds were numbered
// 57-62 before the image-cache GC kinds took 57/58 and the security kinds
// moved to 59-64. These constants pin the ACTUAL wire values written by the
// legacy format.
const (
	legacySecurityKindUpsertScopedCredential         commandKind = 57
	legacySecurityKindDeleteScopedCredentialsByRun   commandKind = 58
	legacySecurityKindDeleteExpiredScopedCredentials commandKind = 59
	legacySecurityKindPutWebhookDeliveryIfAbsent     commandKind = 60
	legacySecurityKindCASWebhookDelivery             commandKind = 61
	legacySecurityKindDeleteExpiredWebhookDeliveries commandKind = 62
)

// apply kinds a raw command through the FSM the way Raft log replay does.
func applyKind(t *testing.T, f *FSM, kind commandKind, payload any) error {
	t.Helper()
	_, err := f.applyCommand(mustCommand(t, kind, payload))
	return err
}

// TestApplyLegacySecurityKinds replays every legacy command kind with
// its exact wire payload and proves the compat shim routes it to the legacy
// semantics: credentials and delivery-dedup records written by the deployed
// legacy format survive a restart with the current format, and no zero-value
// image-cache junk is stored. Removing the shim fails this (kind 57 would land in the
// image-cache handler and store an empty-key entry instead of the
// credential).
func TestApplyLegacySecurityKinds(t *testing.T) {
	f := NewFSM()
	now := time.Now().UTC().Truncate(time.Second)

	// 57: legacy upsert scoped credential.
	cred := &domain.ScopedCredential{
		Hash: "hash-a", RunID: "run-1", Kind: "check", OrgID: "acme",
		Repo: "acme/repo", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := applyKind(t, f, legacySecurityKindUpsertScopedCredential, cmdScopedCredential{Credential: *cred}); err != nil {
		t.Fatalf("legacy upsert scoped credential: %v", err)
	}
	if got := f.state.scopedCredentials["hash-a"]; got == nil || got.RunID != "run-1" {
		t.Fatalf("legacy kind 57 did not store the scoped credential: %#v", got)
	}
	if len(f.state.imageCacheUsage) != 0 {
		t.Fatalf("legacy kind 57 leaked into image-cache usage: %#v", f.state.imageCacheUsage)
	}

	// 60: legacy put webhook delivery if absent (a second identical put is a
	// no-op, exactly like PutIfAbsent).
	delivery := &domain.WebhookDelivery{
		Provider: "github", SourceID: "src-1", DeliveryID: "d-1", OrgID: "acme",
		State: domain.WebhookStateReceived, Attempts: 1,
		ReceivedAt: now, UpdatedAt: now,
	}
	if err := applyKind(t, f, legacySecurityKindPutWebhookDeliveryIfAbsent, cmdWebhookDelivery{Delivery: *delivery}); err != nil {
		t.Fatalf("legacy put webhook delivery: %v", err)
	}
	if got := f.state.webhookDeliveries[webhookDeliveryKey("github", "src-1", "d-1")]; got == nil || got.State != domain.WebhookStateReceived {
		t.Fatalf("legacy kind 60 did not store the delivery: %#v", got)
	}

	// 61: legacy CAS webhook delivery (received -> dispatched).
	if err := applyKind(t, f, legacySecurityKindCASWebhookDelivery, cmdCASWebhookDelivery{
		Provider: "github", SourceID: "src-1", DeliveryID: "d-1",
		Transition: &domain.WebhookDeliveryTransition{
			ExpectedState: domain.WebhookStateReceived,
			ToState:       domain.WebhookStateDispatched,
			Attempts:      1, Result: "checks", At: now,
		},
	}); err != nil {
		t.Fatalf("legacy cas webhook delivery: %v", err)
	}
	if got := f.state.webhookDeliveries[webhookDeliveryKey("github", "src-1", "d-1")]; got == nil || got.State != domain.WebhookStateDispatched {
		t.Fatalf("legacy kind 61 did not apply the CAS transition: %#v", got)
	}

	// 58: legacy delete scoped credentials by run.
	if err := applyKind(t, f, legacySecurityKindDeleteScopedCredentialsByRun, cmdDeleteScopedCredential{RunID: "run-1"}); err != nil {
		t.Fatalf("legacy delete scoped credentials: %v", err)
	}
	if f.state.scopedCredentials["hash-a"] != nil {
		t.Fatal("legacy kind 58 did not delete the run's credentials")
	}

	// 59: legacy delete expired scoped credentials.
	seed := &domain.ScopedCredential{
		Hash: "hash-exp", RunID: "run-2", Kind: "check", OrgID: "acme",
		Repo: "acme/repo", CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Hour),
	}
	if err := applyKind(t, f, kindUpsertScopedCredential, cmdScopedCredential{Credential: *seed}); err != nil {
		t.Fatalf("seed expired credential: %v", err)
	}
	if err := applyKind(t, f, legacySecurityKindDeleteExpiredScopedCredentials, cmdDeleteExpiredScopedCredential{Now: now}); err != nil {
		t.Fatalf("legacy delete expired scoped credentials: %v", err)
	}
	if f.state.scopedCredentials["hash-exp"] != nil {
		t.Fatal("legacy kind 59 did not delete the expired credential")
	}

	// 62: legacy delete expired webhook deliveries (retention window).
	if err := applyKind(t, f, legacySecurityKindDeleteExpiredWebhookDeliveries, cmdDeleteExpiredWebhookDelivery{
		Now: now.Add(72 * time.Hour), Retention: 24 * time.Hour,
	}); err != nil {
		t.Fatalf("legacy delete expired webhook deliveries: %v", err)
	}
	if got := f.state.webhookDeliveries[webhookDeliveryKey("github", "src-1", "d-1")]; got != nil {
		t.Fatalf("legacy kind 62 did not delete the expired delivery: %#v", got)
	}
}

// TestApplyLegacyImageCacheKindsUnchanged proves the legacy image-cache image-cache GC
// payloads on kinds 57/58 still take the image-cache handlers: the legacy
// markers are absent and the shim falls through.
func TestApplyLegacyImageCacheKindsUnchanged(t *testing.T) {
	f := NewFSM()
	now := time.Now().UTC().Truncate(time.Second)
	entry := domain.ImageCacheUsageEntry{
		MirrorID: "m1", Repository: "acme/repo", Tag: "v1", Digest: "sha256:aa",
		FirstSeenAt: now, LastSeenAt: now, LastActivityAt: now,
	}
	if err := applyKind(t, f, kindPutImageCacheUsage, cmdPutImageCacheUsage{Entry: entry}); err != nil {
		t.Fatalf("put image cache usage: %v", err)
	}
	key := domain.ImageCacheUsageKey("m1", "acme/repo", "v1")
	if got := f.state.imageCacheUsage[key]; got == nil || got.Digest != "sha256:aa" {
		t.Fatalf("legacy image-cache kind 57 payload not stored: %#v", got)
	}
	if err := applyKind(t, f, kindDeleteImageCacheUsage, cmdDeleteImageCacheUsage{MirrorID: "m1", Repository: "acme/repo", Tag: "v1"}); err != nil {
		t.Fatalf("delete image cache usage: %v", err)
	}
	if f.state.imageCacheUsage[key] != nil {
		t.Fatal("legacy image-cache kind 58 payload did not delete the usage entry")
	}
	if len(f.state.scopedCredentials) != 0 {
		t.Fatalf("image-cache kinds must never touch scoped credentials: %#v", f.state.scopedCredentials)
	}
}

// TestApplyCurrentSecurityKindsNotCapturedByLegacyShim proves the current
// payload shapes on the renumbered kinds 59-62 take the CURRENT handlers —
// the shim's legacy markers do not match them.
func TestApplyCurrentSecurityKindsNotCapturedByLegacyShim(t *testing.T) {
	f := NewFSM()
	now := time.Now().UTC().Truncate(time.Second)

	// 59 (current): upsert scoped credential {"credential":…} — not the
	// legacy {"now"} delete-expired shape.
	cred := &domain.ScopedCredential{
		Hash: "hash-b", RunID: "run-3", Kind: "workflow", OrgID: "acme",
		Repo: "acme/repo", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := applyKind(t, f, kindUpsertScopedCredential, cmdScopedCredential{Credential: *cred}); err != nil {
		t.Fatalf("current upsert scoped credential: %v", err)
	}
	if f.state.scopedCredentials["hash-b"] == nil {
		t.Fatal("current kind 59 must store the credential")
	}

	// 60 (current): delete by run {"run_id":…} — not the legacy {"delivery"}.
	if err := applyKind(t, f, kindDeleteScopedCredentialsByRun, cmdDeleteScopedCredential{RunID: "run-3"}); err != nil {
		t.Fatalf("current delete by run: %v", err)
	}
	if f.state.scopedCredentials["hash-b"] != nil {
		t.Fatal("current kind 60 must delete the run's credentials")
	}

	// 61 (current): delete expired scoped {"now":…} — not the legacy CAS shape.
	expired := &domain.ScopedCredential{
		Hash: "hash-c", RunID: "run-4", Kind: "check", OrgID: "acme",
		Repo: "acme/repo", CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Hour),
	}
	if err := applyKind(t, f, kindUpsertScopedCredential, cmdScopedCredential{Credential: *expired}); err != nil {
		t.Fatalf("seed expired credential: %v", err)
	}
	if err := applyKind(t, f, kindDeleteExpiredScopedCredentials, cmdDeleteExpiredScopedCredential{Now: now}); err != nil {
		t.Fatalf("current delete expired: %v", err)
	}
	if f.state.scopedCredentials["hash-c"] != nil {
		t.Fatal("current kind 61 must delete the expired credential")
	}

	// 62 (current): put delivery {"delivery":…} — not the legacy {"now","retention"}.
	delivery := &domain.WebhookDelivery{
		Provider: "github", SourceID: "src-1", DeliveryID: "d-2", OrgID: "acme",
		State: domain.WebhookStateReceived, Attempts: 1,
		ReceivedAt: now, UpdatedAt: now,
	}
	if err := applyKind(t, f, kindPutWebhookDeliveryIfAbsent, cmdWebhookDelivery{Delivery: *delivery}); err != nil {
		t.Fatalf("current put delivery: %v", err)
	}
	if got := f.state.webhookDeliveries[webhookDeliveryKey("github", "src-1", "d-2")]; got == nil {
		t.Fatal("current kind 62 must store the delivery")
	}
}

// TestImageCachePutRejectsEmptyKeyEntry proves decode junk (an entry whose
// every key part is empty) can never be stored, so a future payload
// collision cannot poison snapshots or the GC index.
func TestImageCachePutRejectsEmptyKeyEntry(t *testing.T) {
	f := NewFSM()
	if err := applyKind(t, f, kindPutImageCacheUsage, cmdPutImageCacheUsage{}); err == nil {
		t.Fatal("an all-empty image-cache usage entry must be rejected")
	}
	if len(f.state.imageCacheUsage) != 0 {
		t.Fatalf("junk entry stored: %#v", f.state.imageCacheUsage)
	}
}

// TestRestoreLegacySecuritySnapshot restores a snapshot written by the deployed
// legacy build: the state payload carries scoped_credentials and
// webhook_deliveries under the same JSON keys, and no image_cache_usage key
// (legacy had no image-cache GC state — it must decode to nil).
func TestRestoreLegacySecuritySnapshot(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	payload := `{
	  "users": [], "groups": [], "memberships": [], "tokens": [],
	  "projects": [], "orgs": [], "org_members": [],
	  "secrets": [], "forge_sources": [], "environments": [],
	  "check_runs": [], "workflow_defs": [], "workflow_runs": [],
	  "workflow_counters": {}, "traces": [], "meta": {},
	  "scoped_credentials": [
	    {"hash":"hash-s","run_id":"run-9","kind":"check","org_id":"acme",
	     "repo":"acme/repo","expires_at":"` + now.Add(time.Hour).Format(time.RFC3339) + `",
	     "created_at":"` + now.Format(time.RFC3339) + `"}
	  ],
	  "webhook_deliveries": [
	    {"provider":"github","delivery_id":"d-9","source_id":"src-1",
	     "org_id":"acme","state":"dispatched","attempts":1,
	     "received_at":"` + now.Format(time.RFC3339) + `",
	     "updated_at":"` + now.Format(time.RFC3339) + `"}
	  ]
	}`
	f := NewFSM()
	if err := f.Restore(io.NopCloser(strings.NewReader(payload))); err != nil {
		t.Fatalf("Restore legacy snapshot: %v", err)
	}
	if got := f.state.scopedCredentials["hash-s"]; got == nil || got.RunID != "run-9" {
		t.Fatalf("legacy snapshot credential not restored: %#v", got)
	}
	if got := f.state.webhookDeliveries[webhookDeliveryKey("github", "src-1", "d-9")]; got == nil || got.State != domain.WebhookStateDispatched {
		t.Fatalf("legacy snapshot delivery not restored: %#v", got)
	}
	if len(f.state.imageCacheUsage) != 0 {
		t.Fatalf("legacy snapshot must not carry image-cache state: %#v", f.state.imageCacheUsage)
	}
}
