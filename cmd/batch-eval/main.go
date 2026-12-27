package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"revenue-recovery-agent/internal/events"
	"revenue-recovery-agent/internal/metrics"
)

func main() {
	groundTruthFile := flag.String("ground-truth", "data/ground-truth/batch-01.json", "Ground truth JSON file")
	actionsFile := flag.String("actions", "data/synthetic/batch-01-actions.json", "Action results JSON file")
	decisionsFile := flag.String("decisions", "data/synthetic/batch-01-decisions.json", "Decisions JSON file")
	classificationsFile := flag.String("classifications", "data/synthetic/batch-01-classified.json", "Classifications JSON file")
	rawEventsFile := flag.String("raw-events", "data/synthetic/batch-01.json", "Raw events JSON file")
	costPerRetry := flag.Float64("cost-per-retry", 2.50, "Cost per retry attempt in INR")
	outReport := flag.String("out-report", "data/evaluation-report.json", "Output JSON report path")
	flag.Parse()

	// Load ground truth
	gtData, err := os.ReadFile(*groundTruthFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to read ground truth: %v\n", err)
		os.Exit(1)
	}
	var gtList []events.GroundTruth
	if err := json.Unmarshal(gtData, &gtList); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to parse ground truth: %v\n", err)
		os.Exit(1)
	}
	gtMap := make(map[string]events.GroundTruth)
	for _, gt := range gtList {
		gtMap[gt.TransactionID] = gt
	}

	// Load actions
	actionsMap := make(map[string]events.ActionResult)
	if actData, err := os.ReadFile(*actionsFile); err == nil {
		var actList []events.ActionResult
		if err := json.Unmarshal(actData, &actList); err == nil {
			for _, a := range actList {
				actionsMap[a.TransactionID] = a
			}
		}
	}

	// Load decisions
	decisionsMap := make(map[string]events.DecisionRecord)
	if decData, err := os.ReadFile(*decisionsFile); err == nil {
		var decList []events.DecisionRecord
		if err := json.Unmarshal(decData, &decList); err == nil {
			for _, d := range decList {
				decisionsMap[d.TransactionID] = d
			}
		}
	}

	// Load classifications
	clsMap := make(map[string]events.ClassificationRecord)
	if clsData, err := os.ReadFile(*classificationsFile); err == nil {
		var clsList []events.ClassificationRecord
		if err := json.Unmarshal(clsData, &clsList); err == nil {
			for _, c := range clsList {
				clsMap[c.TransactionID] = c
			}
		}
	}

	// Load raw events
	rawMap := make(map[string]events.RawPaymentEvent)
	if rawData, err := os.ReadFile(*rawEventsFile); err == nil {
		var rawList []events.RawPaymentEvent
		if err := json.Unmarshal(rawData, &rawList); err == nil {
			for _, r := range rawList {
				rawMap[r.TransactionID] = r
			}
		}
	}

	evaluator := metrics.NewEvaluator(*costPerRetry)
	report := evaluator.Compute(gtMap, actionsMap, decisionsMap, clsMap, rawMap)

	// Print formatted summary
	report.PrintSummary()

	// Save JSON report
	if reportBytes, err := json.MarshalIndent(dashboardReport(report, gtMap, actionsMap, rawMap), "", "  "); err == nil {
		_ = os.WriteFile(*outReport, reportBytes, 0644)
		fmt.Printf("\n✓ Full evaluation report JSON saved -> %s\n", *outReport)
	}
}

type sliceStat struct {
	TotalTx      int     `json:"total_tx"`
	RiskAmount   float64 `json:"risk_amount"`
	NetRecovered float64 `json:"net_recovered"`
}

// dashboardReport converts the metrics report into the schema read by dashboard/index.html.
func dashboardReport(r metrics.MetricsReport, gt map[string]events.GroundTruth, actions map[string]events.ActionResult, raw map[string]events.RawPaymentEvent) map[string]interface{} {
	var policies []map[string]interface{}
	for _, p := range r.PolicyBenchmarks {
		policies = append(policies, map[string]interface{}{
			"policy_name":       p.PolicyName,
			"description":       p.PolicyDescription,
			"gross_recovered":   p.GrossRecoveredINR,
			"action_cost":       p.TotalActionCostINR,
			"false_retries":     p.FalseRetriesCount,
			"net_recovered":     p.NetRecoveredINR,
			"compliance_vetoes": p.ComplianceVetoes,
		})
	}

	slices := map[string]map[string]*sliceStat{
		"by_merchant_health": {},
		"by_payment_method":  {},
		"by_root_cause":      {},
	}
	for id, g := range gt {
		keys := map[string]string{
			"by_merchant_health": g.MerchantHealthStatus,
			"by_payment_method":  raw[id].PaymentMethod,
			"by_root_cause":      g.TrueCause,
		}
		for name, key := range keys {
			s := slices[name][key]
			if s == nil {
				s = &sliceStat{}
				slices[name][key] = s
			}
			s.TotalTx++
			if g.WasRecoverable {
				s.RiskAmount += g.TrueRecoveryAmount
			}
			s.NetRecovered += actions[id].AmountRecovered - actions[id].ActionCost
		}
	}

	buckets := map[string]map[string]interface{}{}
	for cause, b := range r.ClassificationByBucket {
		buckets[cause] = map[string]interface{}{
			"precision": b.Precision, "recall": b.Recall, "f1": b.F1,
			"tp": b.TruePositives, "fp": b.FalsePositives, "fn": b.FalseNegatives,
		}
	}

	var liftOverNaive float64
	if len(r.PolicyBenchmarks) >= 3 {
		liftOverNaive = r.NetRecoveredINR - r.PolicyBenchmarks[1].NetRecoveredINR
	}

	return map[string]interface{}{
		"summary": map[string]interface{}{
			"total_transactions":       r.TotalTransactions,
			"recoverable_transactions": r.RecoverableTransactions,
			"total_amount_at_risk":     r.TotalAmountAtRisk,
			"gross_amount_recovered":   r.GrossAmountRecovered,
			"gross_recovery_rate":      r.GrossRecoveryRate,
			"net_recovered_inr":        r.NetRecoveredINR,
			"total_action_costs":       r.TotalActionCosts,
			"false_retry_count":        r.FalseRetryCount,
			"macro_f1":                 r.MacroF1,
			"selective_accuracy":       r.SelectiveAccuracy,
			"abstained_count":          r.AbstainedCount,
			"compliance_vetoes":        r.ComplianceVetoCount,
			"circuit_breaker_trips":    r.CircuitBreakerTrips,
			"net_lift_over_naive":      liftOverNaive,
		},
		"policy_benchmarks": policies,
		"slices":            slices,
		"bucket_metrics":    buckets,
		"confusion_matrix":  r.ConfusionMatrix,
	}
}
