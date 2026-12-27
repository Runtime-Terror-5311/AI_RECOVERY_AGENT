// Command drain releases the retry queue: payments held because their merchant was
// paused are decided and executed once the merchant is healthy again.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"revenue-recovery-agent/internal/audit"
	"revenue-recovery-agent/internal/decide"
	"revenue-recovery-agent/internal/events"
	"revenue-recovery-agent/internal/execute"
)

// healthyFailureRate is the merchant failure rate assumed once an outage is over.
const healthyFailureRate = 0.05

type summary struct {
	MerchantRecovered bool    `json:"merchant_recovered"`
	SuccessFactor     float64 `json:"success_factor"`
	Queued            int     `json:"queued"`
	Released          int     `json:"released"`
	Recovered         int     `json:"recovered"`
	AmountRecovered   float64 `json:"amount_recovered"`
}

func read(path string, v interface{}) {
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, v)
	}
	if err != nil {
		fail("reading "+path, err)
	}
}

func write(path string, v interface{}) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err == nil {
		err = os.WriteFile(path, data, 0644)
	}
	if err != nil {
		fail("writing "+path, err)
	}
}

func fail(what string, err error) {
	fmt.Fprintf(os.Stderr, "Error %s: %v\n", what, err)
	os.Exit(1)
}

func main() {
	eventsFile := flag.String("raw-events", "data/synthetic/batch-01.json", "Raw events")
	clsFile := flag.String("classifications", "data/synthetic/batch-01-classified.json", "Classifications")
	decFile := flag.String("decisions", "data/synthetic/batch-01-decisions.json", "Original decisions")
	actFile := flag.String("actions", "data/synthetic/batch-01-actions.json", "Action results, updated in place")
	truthFile := flag.String("ground-truth", "data/ground-truth/batch-01.json", "Ground truth, read only by the simulator")
	auditFile := flag.String("audit-log", "data/audit.jsonl", "Audit log")
	outFile := flag.String("out", "data/queue.json", "Queue summary")
	recovered := flag.Bool("merchant-recovered", true, "Simulation scenario: has the paused merchant become healthy?")
	factor := flag.Float64("success-factor", 0.8, "Share of normal success left after the wait (some customers give up)")
	seed := flag.Int64("seed", 43, "Random seed for simulated outcomes")
	flag.Parse()

	var raws []events.RawPaymentEvent
	var classes []events.ClassificationRecord
	var decisions []events.DecisionRecord
	var actions []events.ActionResult
	var truths []events.GroundTruth
	read(*eventsFile, &raws)
	read(*clsFile, &classes)
	read(*decFile, &decisions)
	read(*actFile, &actions)
	read(*truthFile, &truths)

	rawByID := map[string]events.RawPaymentEvent{}
	for _, r := range raws {
		rawByID[r.TransactionID] = r
	}
	classByID := map[string]events.ClassificationRecord{}
	for _, c := range classes {
		classByID[c.TransactionID] = c
	}
	position := map[string]int{}
	for i, a := range actions {
		position[a.TransactionID] = i
	}

	executor := execute.NewProbabilisticExecutor(200, *seed)
	executor.SuccessFactor = *factor
	executor.Unrecoverable = map[string]bool{}
	for _, t := range truths {
		if !t.WasRecoverable {
			executor.Unrecoverable[t.TransactionID] = true
		}
	}

	store, err := audit.NewJSONLStore(*auditFile)
	if err != nil {
		fail("opening audit log", err)
	}
	defer store.Close()

	engine := decide.NewEngine()
	ctx := context.Background()
	out := summary{MerchantRecovered: *recovered, SuccessFactor: *factor}

	for _, held := range decisions {
		if held.DecisionType != events.DecisionTypeCircuitHalted {
			continue
		}
		out.Queued++
		i, ok := position[held.TransactionID]
		if !*recovered || !ok {
			continue
		}
		raw := rawByID[held.TransactionID]

		// Every other safety rule still applies to a released payment.
		decision, err := engine.Decide(ctx, classByID[held.TransactionID], decide.TransactionContext{
			AttemptCount:        raw.AttemptNumber - 1,
			MerchantID:          raw.MerchantID,
			MerchantFailureRate: healthyFailureRate,
			PaymentMethod:       raw.PaymentMethod,
			Amount:              raw.Amount,
			Currency:            raw.Currency,
			FirstFailedAt:       raw.Timestamp,
		})
		if err != nil {
			fail("deciding "+held.TransactionID, err)
		}
		result, err := executor.Execute(ctx, decision, raw.Amount, raw.PaymentMethod)
		if err != nil {
			fail("executing "+held.TransactionID, err)
		}
		actions[i] = result
		out.Released++
		if result.AmountRecovered > 0 {
			out.Recovered++
			out.AmountRecovered += result.AmountRecovered
		}

		for stage, value := range map[string]interface{}{events.StageDecide: decision, events.StageExecute: result} {
			payload, _ := json.Marshal(value)
			if err := store.Append(ctx, events.AuditLogEntry{
				AuditID:       fmt.Sprintf("aud_queue_%s_%s", stage, held.TransactionID),
				CorrelationID: held.TransactionID,
				TransactionID: held.TransactionID,
				MerchantID:    raw.MerchantID,
				Stage:         stage,
				Payload:       payload,
				Timestamp:     result.ExecutedAt,
			}); err != nil {
				fail("writing audit log", err)
			}
		}
	}

	write(*actFile, actions)
	write(*outFile, out)
	fmt.Printf("✓ Retry queue: %d held, %d released, %d recovered (₹%.2f)\n",
		out.Queued, out.Released, out.Recovered, out.AmountRecovered)
}
