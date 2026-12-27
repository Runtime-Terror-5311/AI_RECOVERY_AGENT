package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestBatchScript runs the real batch script in a scratch copy of the repository,
// so a broken flag or report format fails the build without touching data/.
func TestBatchScript(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"go.mod", "cmd", "internal", "scripts"} {
		src, err := filepath.Abs(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("cp", "-R", src, filepath.Join(dir, name)).CombinedOutput(); err != nil {
			t.Fatalf("copy %s: %v %s", name, err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", "scripts/run-batch.sh")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("batch failed: %v\n%s", err, out)
	}

	var actions []struct {
		ID     string  `json:"transaction_id"`
		Amount float64 `json:"amount_recovered"`
	}
	var truths []struct {
		ID          string `json:"transaction_id"`
		Recoverable bool   `json:"was_recoverable"`
	}
	for path, target := range map[string]interface{}{
		"data/synthetic/batch-01-actions.json": &actions,
		"data/ground-truth/batch-01.json":      &truths,
	} {
		raw, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, target); err != nil {
			t.Fatal(err)
		}
	}
	recoverable := map[string]bool{}
	for _, g := range truths {
		recoverable[g.ID] = g.Recoverable
	}
	for _, a := range actions {
		if a.Amount > 0 && !recoverable[a.ID] {
			t.Fatalf("%s is unrecoverable but the simulator paid out", a.ID)
		}
	}

	data, err := os.ReadFile(filepath.Join(dir, "data", "evaluation-report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Summary struct {
			Total        int     `json:"total_transactions"`
			Recovered    float64 `json:"gross_amount_recovered"`
			Trips        int     `json:"circuit_breaker_trips"`
			FalseRetries int     `json:"false_retry_count"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	s := report.Summary
	if s.Total != 100 || s.Recovered <= 0 {
		t.Fatalf("unexpected totals: %+v", s)
	}
	if s.Trips == 0 || s.Trips > 60 {
		t.Fatalf("only the degraded merchant should be paused, got %d of %d", s.Trips, s.Total)
	}
}
