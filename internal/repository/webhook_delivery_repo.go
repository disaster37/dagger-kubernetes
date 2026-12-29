package repository

import (
	"context"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// WebhookDeliveryRepo is the Raft implementation of
// domain.WebhookDeliveryRepository. It is the delivery-dedup gate that makes a
// replayed forge webhook a no-op after a terminal outcome (SEC-007).
type WebhookDeliveryRepo struct{ store *RaftStore }

var _ domain.WebhookDeliveryRepository = (*WebhookDeliveryRepo)(nil)

// NewWebhookDeliveryRepo returns a WebhookDeliveryRepo.
func NewWebhookDeliveryRepo(store *RaftStore) *WebhookDeliveryRepo {
	return &WebhookDeliveryRepo{store: store}
}

// cmdWebhookDelivery carries one delivery record.
type cmdWebhookDelivery struct {
	Delivery domain.WebhookDelivery `json:"delivery"`
}

// cmdCASWebhookDelivery carries a deterministic state transition.
type cmdCASWebhookDelivery struct {
	Provider   string                            `json:"provider"`
	SourceID   string                            `json:"source_id"`
	DeliveryID string                            `json:"delivery_id"`
	Transition *domain.WebhookDeliveryTransition `json:"transition"`
}

// cmdDeleteExpiredWebhookDelivery removes terminal records older than the
// retention window, evaluated at the replicated Now timestamp.
type cmdDeleteExpiredWebhookDelivery struct {
	Now       time.Time     `json:"now"`
	Retention time.Duration `json:"retention"`
}

// webhookCASResult is the FSM response for a CAS command.
type webhookCASResult struct {
	applied bool
	current *domain.WebhookDelivery
}

// webhookDeliveryKey builds the FSM map key for one delivery.
func webhookDeliveryKey(provider, sourceID, deliveryID string) string {
	return provider + "\x00" + sourceID + "\x00" + deliveryID
}

// PutIfAbsent stores d when the delivery is new.
func (r *WebhookDeliveryRepo) PutIfAbsent(ctx context.Context, d *domain.WebhookDelivery) (bool, error) {
	if d == nil || d.DeliveryID == "" || d.SourceID == "" {
		return false, domain.ErrValidation
	}
	resp, err := r.store.applyCtxResponse(ctx, kindPutWebhookDeliveryIfAbsent, cmdWebhookDelivery{Delivery: *d})
	if err != nil {
		return false, err
	}
	stored, _ := resp.(bool)
	return stored, nil
}

// Get returns the delivery record or ErrNotFound.
func (r *WebhookDeliveryRepo) Get(ctx context.Context, provider, sourceID, deliveryID string) (*domain.WebhookDelivery, error) {
	return r.store.fsmRead().readWebhookDelivery(provider, sourceID, deliveryID)
}

// CAS applies tr atomically when the stored state matches tr.ExpectedState.
func (r *WebhookDeliveryRepo) CAS(ctx context.Context, provider, sourceID, deliveryID string, tr *domain.WebhookDeliveryTransition) (bool, *domain.WebhookDelivery, error) {
	payload := cmdCASWebhookDelivery{Provider: provider, SourceID: sourceID, DeliveryID: deliveryID, Transition: tr}
	resp, err := r.store.applyCtxResponse(ctx, kindCASWebhookDelivery, payload)
	if err != nil {
		return false, nil, err
	}
	res, _ := resp.(webhookCASResult)
	return res.applied, res.current, nil
}

// DeleteExpired removes terminal records older than retention.
func (r *WebhookDeliveryRepo) DeleteExpired(ctx context.Context, now time.Time, retention time.Duration) (int, error) {
	payload := cmdDeleteExpiredWebhookDelivery{Now: now, Retention: retention}
	resp, err := r.store.applyCtxResponse(ctx, kindDeleteExpiredWebhookDeliveries, payload)
	if err != nil {
		return 0, err
	}
	removed, _ := resp.(int)
	return removed, nil
}

// putWebhookDeliveryIfAbsent inserts d when the delivery key is unused.
func (s *fsmState) putWebhookDeliveryIfAbsent(d *domain.WebhookDelivery) bool {
	key := webhookDeliveryKey(d.Provider, d.SourceID, d.DeliveryID)
	if _, ok := s.webhookDeliveries[key]; ok {
		return false
	}
	cp := *d
	s.webhookDeliveries[key] = &cp
	return true
}

// casWebhookDelivery applies tr to the stored record when its state matches.
func (s *fsmState) casWebhookDelivery(provider, sourceID, deliveryID string, tr *domain.WebhookDeliveryTransition) (bool, *domain.WebhookDelivery) {
	key := webhookDeliveryKey(provider, sourceID, deliveryID)
	rec, ok := s.webhookDeliveries[key]
	if !ok {
		return false, nil
	}
	current := *rec
	if rec.State != tr.ExpectedState {
		return false, &current
	}
	rec.State = tr.ToState
	if tr.Attempts > 0 {
		rec.Attempts = tr.Attempts
	}
	rec.Result = tr.Result
	rec.UpdatedAt = tr.At
	updated := *rec
	return true, &updated
}

// deleteExpiredWebhookDeliveries removes terminal records older than retention.
func (s *fsmState) deleteExpiredWebhookDeliveries(now time.Time, retention time.Duration) int {
	removed := 0
	for key, rec := range s.webhookDeliveries {
		if !rec.Terminal() {
			continue
		}
		if now.Sub(rec.UpdatedAt) < retention {
			continue
		}
		delete(s.webhookDeliveries, key)
		removed++
	}
	return removed
}

// readWebhookDelivery returns a copy of one delivery record.
func (f *FSM) readWebhookDelivery(provider, sourceID, deliveryID string) (*domain.WebhookDelivery, error) {
	s := f.state
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.webhookDeliveries[webhookDeliveryKey(provider, sourceID, deliveryID)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}
