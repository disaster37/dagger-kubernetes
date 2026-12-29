package service

import (
	"context"
	"errors"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// maxWebhookDeliveryAttempts bounds how many times a delivery that failed
// transiently may be retried before it is marked failed_permanent.
const maxWebhookDeliveryAttempts = 3

// defaultWebhookDedupProcessingTimeout is how long a delivery may stay in the
// "received" state before a redelivery may take it over (a crash between the
// claim and the outcome write).
const defaultWebhookDedupProcessingTimeout = 5 * time.Minute

// defaultWebhookDedupRetention keeps terminal delivery records for 72h.
const defaultWebhookDedupRetention = 72 * time.Hour

// deliveryAdmit is the dedup gate decision for one forge delivery.
type deliveryAdmit int

const (
	// admitFresh means no prior delivery was recorded: the record guard applies.
	admitFresh deliveryAdmit = iota
	// admitRetry means the previous attempt failed transiently: the guard is
	// skipped and the run is reset to running with a fresh credential.
	admitRetry
	// admitDuplicate means the delivery is terminal or still in flight: no-op.
	admitDuplicate
)

// deliveryGate carries the dedup decision plus the observed delivery state (for
// logging) and the record key used by finishDelivery.
type deliveryGate struct {
	decision   deliveryAdmit
	provider   string
	sourceID   string
	deliveryID string
	state      string
	result     string
}

// webhookDeliveryID extracts the provider delivery ID header (SEC-007).
func webhookDeliveryID(provider domain.ForgeKind, headers map[string]string) string {
	switch provider {
	case domain.ForgeGitHub:
		return headers["X-GitHub-Delivery"]
	case domain.ForgeGitLab:
		return headers["X-Gitlab-Event-UUID"]
	case domain.ForgeGitea:
		return headers["X-Gitea-Event-UUID"]
	default:
		return ""
	}
}

// admitDelivery runs the delivery-dedup gate. With no delivery ID header the
// gate admits the delivery (the record guard still applies), because a forge
// that sends no ID cannot be de-duplicated; the record guard keeps dispatch
// idempotent in that case.
func (s *ChecksService) admitDelivery(ctx context.Context, provider domain.ForgeKind, src *domain.ForgeSource, headers map[string]string) (deliveryGate, error) {
	gate := deliveryGate{decision: admitFresh, provider: string(provider), sourceID: src.ID}
	deliveryID := webhookDeliveryID(provider, headers)
	if s.deliveries == nil || deliveryID == "" {
		return gate, nil
	}
	gate.deliveryID = deliveryID
	now := time.Now().UTC()
	record := &domain.WebhookDelivery{
		Provider:   string(provider),
		DeliveryID: deliveryID,
		SourceID:   src.ID,
		OrgID:      src.OrgID,
		State:      domain.WebhookStateReceived,
		Attempts:   1,
		ReceivedAt: now,
		UpdatedAt:  now,
	}
	stored, err := s.deliveries.PutIfAbsent(ctx, record)
	if err != nil {
		return deliveryGate{}, err
	}
	if stored {
		gate.state = domain.WebhookStateReceived
		return gate, nil
	}
	current, err := s.deliveries.Get(ctx, string(provider), src.ID, deliveryID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			// Raced with retention cleanup: treat as a fresh delivery.
			return gate, nil
		}
		return deliveryGate{}, err
	}
	gate.state = current.State
	switch current.State {
	case domain.WebhookStateFailed:
		if current.Attempts >= maxWebhookDeliveryAttempts {
			_, _, casErr := s.deliveries.CAS(ctx, string(provider), src.ID, deliveryID, &domain.WebhookDeliveryTransition{
				ExpectedState: domain.WebhookStateFailed,
				ToState:       domain.WebhookStateFailedPermanent,
				Result:        "retry attempts exhausted",
				At:            now,
			})
			if casErr != nil {
				return deliveryGate{}, casErr
			}
			gate.decision = admitDuplicate
			gate.result = "attempts_exhausted"
			return gate, nil
		}
		applied, updated, casErr := s.deliveries.CAS(ctx, string(provider), src.ID, deliveryID, &domain.WebhookDeliveryTransition{
			ExpectedState: domain.WebhookStateFailed,
			ToState:       domain.WebhookStateReceived,
			Attempts:      current.Attempts + 1,
			Result:        "retry",
			At:            now,
		})
		if casErr != nil {
			return deliveryGate{}, casErr
		}
		if !applied {
			gate.decision = admitDuplicate
			gate.result = "concurrent_transition"
			if updated != nil {
				gate.state = updated.State
			}
			return gate, nil
		}
		gate.decision = admitRetry
		gate.state = domain.WebhookStateReceived
		return gate, nil
	case domain.WebhookStateReceived:
		if now.Sub(current.UpdatedAt) <= s.dedupProcessingTimeout() {
			gate.decision = admitDuplicate
			gate.result = "in_flight"
			return gate, nil
		}
		applied, updated, casErr := s.deliveries.CAS(ctx, string(provider), src.ID, deliveryID, &domain.WebhookDeliveryTransition{
			ExpectedState: domain.WebhookStateReceived,
			ToState:       domain.WebhookStateReceived,
			Attempts:      current.Attempts + 1,
			Result:        "stale_processing_reclaim",
			At:            now,
		})
		if casErr != nil {
			return deliveryGate{}, casErr
		}
		if !applied {
			gate.decision = admitDuplicate
			gate.result = "concurrent_transition"
			if updated != nil {
				gate.state = updated.State
			}
			return gate, nil
		}
		gate.decision = admitRetry
		return gate, nil
	default:
		// Every other state is terminal.
		gate.decision = admitDuplicate
		gate.result = "terminal"
		return gate, nil
	}
}

// finishDelivery records the delivery outcome. It is a no-op when the gate has
// no delivery record (no delivery-ID header or no repository wired).
func (s *ChecksService) finishDelivery(ctx context.Context, gate *deliveryGate, state, result string) {
	if s.deliveries == nil || gate.deliveryID == "" {
		return
	}
	if _, _, err := s.deliveries.CAS(ctx, gate.provider, gate.sourceID, gate.deliveryID, &domain.WebhookDeliveryTransition{
		ExpectedState: domain.WebhookStateReceived,
		ToState:       state,
		Result:        result,
		At:            time.Now().UTC(),
	}); err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{
			"source_id":   gate.sourceID,
			"delivery_id": gate.deliveryID,
			"state":       state,
		}).Warn("webhook delivery outcome not recorded")
	}
}

// finishDeliveryOutcome maps a sub-handler result onto the delivery state.
func (s *ChecksService) finishDeliveryOutcome(ctx context.Context, gate *deliveryGate, res *WebhookResult, err error) {
	switch {
	case err != nil:
		s.finishDelivery(ctx, gate, domain.WebhookStateFailed, "handler_error")
	case res != nil && res.Ignored:
		s.finishDelivery(ctx, gate, domain.WebhookStateIgnored, res.Reason)
	default:
		s.finishDelivery(ctx, gate, domain.WebhookStateDispatched, "dispatched")
	}
}

// dedupProcessingTimeout bounds how long a delivery may stay "received" before a
// redelivery may reclaim it.
func (s *ChecksService) dedupProcessingTimeout() time.Duration {
	if s.webhookDedupProcessingTimeout <= 0 {
		return defaultWebhookDedupProcessingTimeout
	}
	return s.webhookDedupProcessingTimeout
}

// checkRunTerminal reports whether a check-run status is final.
func checkRunTerminal(status string) bool {
	switch status {
	case "success", "failed", "canceled", "skipped":
		return true
	default:
		return false
	}
}
