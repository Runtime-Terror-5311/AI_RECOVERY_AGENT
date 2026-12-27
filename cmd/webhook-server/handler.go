package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"revenue-recovery-agent/internal/audit"
	"revenue-recovery-agent/internal/classify"
	"revenue-recovery-agent/internal/decide"
	"revenue-recovery-agent/internal/events"
	"revenue-recovery-agent/internal/execute"
	"revenue-recovery-agent/internal/razorpay"
)

const (
	// webhookSource marks live events so the dashboard lists them separately from batch runs.
	webhookSource = "webhook"
	healthWindow  = 15 * time.Minute
	// minHealthEvents avoids pausing a merchant on the evidence of one or two payments.
	minHealthEvents = 5
	defaultFailRate = 0.05
)

type webhookHandler struct {
	// mu makes "have we seen this payment?" and recording it one atomic step.
	mu         sync.Mutex
	secret     string
	auditPath  string
	classifier *classify.RuleClassifier
	engine     *decide.Engine
	executor   *execute.ProbabilisticExecutor
}

func newWebhookHandler(secret, auditPath string) *webhookHandler {
	return &webhookHandler{
		secret:     secret,
		auditPath:  auditPath,
		classifier: classify.NewRuleClassifier(),
		engine:     decide.NewEngine(),
		executor:   execute.NewProbabilisticExecutor(50, 0),
	}
}

// history reports whether this payment event was already handled, and the merchant's
// failure rate over the recent window (counting the incoming event).
func history(entries []events.AuditLogEntry, raw events.RawPaymentEvent, now time.Time) (bool, float64) {
	total, failed := 1, 0
	if raw.EventType != events.EventTypePaymentSuccess {
		failed = 1
	}
	duplicate := false
	for _, e := range entries {
		if e.CorrelationID != webhookSource || e.Stage != events.StageIngest {
			continue
		}
		var seen events.NormalizedEvent
		if json.Unmarshal(e.Payload, &seen) != nil {
			continue
		}
		if seen.TransactionID == raw.TransactionID && seen.EventType == raw.EventType {
			duplicate = true
		}
		if e.MerchantID == raw.MerchantID && now.Sub(e.Timestamp) <= healthWindow {
			total++
			if seen.EventType != events.EventTypePaymentSuccess {
				failed++
			}
		}
	}
	if total < minHealthEvents {
		return duplicate, defaultFailRate
	}
	return duplicate, float64(failed) / float64(total)
}

func reply(w http.ResponseWriter, body map[string]interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (h *webhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}

	// Signature verification if secret is configured
	if h.secret != "" && !razorpay.VerifyWebhookSignature(body, r.Header.Get("X-Razorpay-Signature"), h.secret) {
		log.Printf("⚠️  Invalid webhook signature received!")
		http.Error(w, "Invalid signature", http.StatusUnauthorized)
		return
	}

	wp, err := razorpay.ParseWebhook(body)
	if err != nil {
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	log.Printf("📥 [Webhook Received] Event: %s | Account: %s", wp.Event, wp.AccountID)

	raw, err := wp.ToRawPaymentEvent()
	if err != nil {
		log.Printf("⚠️  Ignored webhook without payment entity: %v", err)
		w.WriteHeader(http.StatusOK)
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// Opened per request so that a batch run replacing the log does not orphan our writes.
	store, err := audit.NewJSONLStore(h.auditPath)
	if err != nil {
		log.Printf("Audit open error: %v", err)
		http.Error(w, "Audit log unavailable", http.StatusInternalServerError)
		return
	}
	defer store.Close()

	ctx := context.Background()
	entries, err := store.GetAll(ctx)
	if err != nil {
		log.Printf("Audit read error: %v", err)
		http.Error(w, "Audit log unavailable", http.StatusInternalServerError)
		return
	}

	now := time.Now().UTC()
	duplicate, failRate := history(entries, raw, now)
	if duplicate {
		log.Printf("🔁 [Duplicate] Txn: %s already handled; ignored", raw.TransactionID)
		reply(w, map[string]interface{}{"status": "duplicate_ignored", "transaction_id": raw.TransactionID})
		return
	}

	recordFor := func(raw events.RawPaymentEvent, stage string, value interface{}) {
		payload, _ := json.Marshal(value)
		if err := store.Append(ctx, events.AuditLogEntry{
			AuditID:       fmt.Sprintf("aud_%s_%s_%d", stage, raw.EventID, time.Now().UnixNano()),
			CorrelationID: webhookSource,
			TransactionID: raw.TransactionID,
			MerchantID:    raw.MerchantID,
			Stage:         stage,
			Payload:       payload,
			Timestamp:     time.Now().UTC(),
		}); err != nil {
			log.Printf("Audit write error: %v", err)
		}
	}
	record := func(stage string, value interface{}) { recordFor(raw, stage, value) }

	// If this event shows the merchant is healthy, held payments go first.
	released := []string{}
	if failRate <= h.engine.MerchantBreakerThreshold {
		items := queued(entries, raw.MerchantID)
		if raw.EventType == events.EventTypePaymentSuccess {
			// No point retrying a payment that has just succeeded.
			kept := items[:0]
			for _, n := range items {
				if n.TransactionID != raw.TransactionID {
					kept = append(kept, n)
				}
			}
			items = kept
		}
		released = h.release(ctx, items, failRate, recordFor)
	}

	norm := events.NormalizedEvent{RawPaymentEvent: raw, NormalizedAt: now, SchemaVersion: "1.0"}
	record(events.StageIngest, norm)

	// A successful payment needs no recovery.
	if raw.EventType == events.EventTypePaymentSuccess {
		reply(w, map[string]interface{}{"status": "ignored_successful_payment", "transaction_id": raw.TransactionID, "released_from_queue": released})
		return
	}

	cls, err := h.classifier.Classify(ctx, norm)
	if err != nil {
		log.Printf("Classifier error: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	record(events.StageClassify, cls)
	log.Printf("🔍 [Classified] Txn: %s | Root Cause: %s (Confidence: %.2f)", cls.TransactionID, cls.RootCause, cls.Confidence)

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
		log.Printf("Decision error: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	record(events.StageDecide, decision)
	log.Printf("⚖️  [Decided] Action: %s | Merchant failure rate: %.0f%%", decision.Action, failRate*100)

	res, err := h.executor.Execute(ctx, decision, raw.Amount, raw.PaymentMethod)
	if err != nil {
		log.Printf("Executor error: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	record(events.StageExecute, res)
	log.Printf("⚡ [Executed] Result: %s | Recovered: INR %.2f", res.ActionResult, res.AmountRecovered)

	reply(w, map[string]interface{}{
		"status":         "processed",
		"transaction_id": raw.TransactionID,
		"root_cause":     cls.RootCause,
		"action":         decision.Action,
		"outcome":        res.ActionResult,

		"released_from_queue": released,
	})
}
