package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func send(h http.Handler, id, event string) string {
	body := fmt.Sprintf(`{"account_id":"acc_test","event":%q,"payload":{"payment":{"entity":{"id":%q,"amount":100000,"method":"card","error_code":"GATEWAY_TIMEOUT"}}}}`, event, id)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body)))
	return w.Body.String()
}

func TestDuplicateIsIgnored(t *testing.T) {
	h := newWebhookHandler("", filepath.Join(t.TempDir(), "audit.jsonl"))
	if got := send(h, "pay_1", "payment.failed"); !strings.Contains(got, `"processed"`) {
		t.Fatalf("first delivery: %s", got)
	}
	if got := send(h, "pay_1", "payment.failed"); !strings.Contains(got, "duplicate_ignored") {
		t.Fatalf("second delivery: %s", got)
	}
}

func TestFailingMerchantIsPaused(t *testing.T) {
	h := newWebhookHandler("", filepath.Join(t.TempDir(), "audit.jsonl"))
	for i := 1; i < minHealthEvents; i++ {
		if got := send(h, fmt.Sprintf("pay_%d", i), "payment.failed"); strings.Contains(got, "halt_merchant") {
			t.Fatalf("paused too early at event %d: %s", i, got)
		}
	}
	if got := send(h, "pay_last", "payment.failed"); !strings.Contains(got, "halt_merchant") {
		t.Fatalf("expected the merchant to be paused: %s", got)
	}
}

func TestHealthyMerchantIsNotPaused(t *testing.T) {
	h := newWebhookHandler("", filepath.Join(t.TempDir(), "audit.jsonl"))
	for i := 0; i < 8; i++ {
		send(h, fmt.Sprintf("pay_ok_%d", i), "payment.captured")
	}
	if got := send(h, "pay_bad", "payment.failed"); strings.Contains(got, "halt_merchant") {
		t.Fatalf("healthy merchant paused: %s", got)
	}
}

func TestSurvivesLogReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	h := newWebhookHandler("", path)
	send(h, "pay_1", "payment.failed")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	send(h, "pay_2", "payment.failed")
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "pay_2") {
		t.Fatalf("event lost after log was replaced: %v", err)
	}
}

func TestBadSignatureIsRejected(t *testing.T) {
	h := newWebhookHandler("secret", filepath.Join(t.TempDir(), "audit.jsonl"))
	if got := send(h, "pay_1", "payment.failed"); !strings.Contains(got, "Invalid signature") {
		t.Fatalf("unsigned request accepted: %s", got)
	}
}

func TestHeldPaymentsAreReleasedOnceHealthy(t *testing.T) {
	h := newWebhookHandler("", filepath.Join(t.TempDir(), "audit.jsonl"))
	for i := 1; i <= minHealthEvents; i++ {
		send(h, fmt.Sprintf("pay_%d", i), "payment.failed")
	}
	// Five failures: the fifth is held. Successes bring the failure rate to 40% or less.
	released := ""
	for i := 0; i < 10 && released == ""; i++ {
		if got := send(h, fmt.Sprintf("pay_ok_%d", i), "payment.captured"); strings.Contains(got, "pay_5") {
			released = got
			if i < 7 {
				t.Fatalf("released while still unhealthy, after %d successes", i+1)
			}
		}
	}
	if released == "" {
		t.Fatal("held payment was never released")
	}
	if got := send(h, "pay_ok_again", "payment.captured"); strings.Contains(got, "pay_5") {
		t.Fatalf("released twice: %s", got)
	}
}
