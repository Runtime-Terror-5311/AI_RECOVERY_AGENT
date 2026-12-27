package main

import (
	"context"
	"encoding/json"
	"log"

	"revenue-recovery-agent/internal/decide"
	"revenue-recovery-agent/internal/events"
)

// queued returns the merchant's payments that are still held, oldest first.
func queued(entries []events.AuditLogEntry, merchantID string) []events.NormalizedEvent {
	var order []string
	seen := map[string]events.NormalizedEvent{}
	held := map[string]bool{}
	for _, e := range entries {
		if e.CorrelationID != webhookSource || e.MerchantID != merchantID {
			continue
		}
		switch e.Stage {
		case events.StageIngest:
			var n events.NormalizedEvent
			if json.Unmarshal(e.Payload, &n) != nil {
				continue
			}
			if n.EventType == events.EventTypePaymentSuccess {
				held[n.TransactionID] = false // it went through without our help
				continue
			}
			if _, ok := seen[n.TransactionID]; !ok {
				order = append(order, n.TransactionID)
			}
			seen[n.TransactionID] = n
		case events.StageDecide:
			var d events.DecisionRecord
			if json.Unmarshal(e.Payload, &d) == nil {
				held[d.TransactionID] = d.DecisionType == events.DecisionTypeCircuitHalted
			}
		}
	}
	var out []events.NormalizedEvent
	for _, id := range order {
		if held[id] {
			out = append(out, seen[id])
		}
	}
	return out
}

// release processes held payments once the merchant is healthy again, and returns their IDs.
func (h *webhookHandler) release(ctx context.Context, items []events.NormalizedEvent, failRate float64,
	record func(events.RawPaymentEvent, string, interface{})) []string {
	released := []string{}
	for _, n := range items {
		raw := n.RawPaymentEvent
		cls, err := h.classifier.Classify(ctx, n)
		if err != nil {
			log.Printf("Queue classify error: %v", err)
			continue
		}
		decision, err := h.engine.Decide(ctx, cls, decide.TransactionContext{
			AttemptCount:        raw.AttemptNumber - 1,
			MerchantID:          raw.MerchantID,
			MerchantFailureRate: failRate,
			PaymentMethod:       raw.PaymentMethod,
			Amount:              raw.Amount,
			Currency:            raw.Currency,
			FirstFailedAt:       raw.Timestamp,
		})
		if err != nil {
			log.Printf("Queue decision error: %v", err)
			continue
		}
		res, err := h.executor.Execute(ctx, decision, raw.Amount, raw.PaymentMethod)
		if err != nil {
			log.Printf("Queue execution error: %v", err)
			continue
		}
		record(raw, events.StageDecide, decision)
		record(raw, events.StageExecute, res)
		log.Printf("📤 [Released from queue] Txn: %s | %s → %s", raw.TransactionID, decision.Action, res.ActionResult)
		released = append(released, raw.TransactionID)
	}
	return released
}
