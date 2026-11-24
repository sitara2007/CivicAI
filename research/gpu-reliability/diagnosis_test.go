package gpureliability

import (
	"math"
	"testing"
	"time"
)

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func testIncident() Incident {
	return Incident{
		JobID: "job-1",
		Baseline: JobWindow{
			Interval:        interval(0, 10),
			CollectiveP95MS: 10,
			RankStepP95MS:   map[string]float64{"r0": 10, "r1": 10, "r2": 10, "r3": 10},
		},
		Fault: JobWindow{
			Interval:        interval(10, 20),
			CollectiveP95MS: 20,
			RankStepP95MS:   map[string]float64{"r0": 20, "r1": 20, "r2": 20, "r3": 20},
		},
	}
}

func TestDiagnoseCorroboratesNetworkCongestion(t *testing.T) {
	incident := testIncident()
	incident.FaultLinks = []LinkEvidence{{
		ID:               "link-a",
		Interval:         interval(10, 20),
		UtilizationRatio: number(0.96),
		RetryDelta:       number(4),
		DropDelta:        number(0),
		AffectedRanks:    []string{"r0", "r1"},
	}}

	got, err := Diagnose(incident, SyntheticPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if got.Diagnosis != DiagnosisNetwork || got.Confidence != ConfidenceCorroborated {
		t.Fatalf("diagnosis = %q (%q), want corroborated network candidate", got.Diagnosis, got.Confidence)
	}
	if len(got.Candidates) != 1 || len(got.CorrelatedEntities) != 1 || got.CorrelatedEntities[0] != "link:link-a" {
		t.Fatalf("unexpected correlation result: %+v", got)
	}
	foundRetryFinding := false
	for _, finding := range got.Findings {
		if finding.Signal == "link_retry_delta" && finding.Value == 4 && finding.Threshold == 1 {
			foundRetryFinding = true
		}
	}
	if !foundRetryFinding {
		t.Fatalf("result omitted measured retry evidence: %+v", got.Findings)
	}
}

func TestDiagnoseDoesNotConfuseUtilizationWithCongestion(t *testing.T) {
	incident := testIncident()
	incident.FaultLinks = []LinkEvidence{{
		ID:               "link-a",
		Interval:         interval(10, 20),
		UtilizationRatio: number(0.99),
		RetryDelta:       number(0),
		DropDelta:        number(0),
		AffectedRanks:    []string{"r0", "r1"},
	}}

	got, err := Diagnose(incident, SyntheticPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if got.Diagnosis != DiagnosisUnattributed || got.Confidence != ConfidenceSymptomOnly {
		t.Fatalf("diagnosis = %q (%q), want unattributed symptom", got.Diagnosis, got.Confidence)
	}
}

func TestDiagnoseFindsGPUThrottleAndWorkloadImbalance(t *testing.T) {
	t.Run("gpu throttle", func(t *testing.T) {
		incident := testIncident()
		incident.FaultGPUs = []GPUEvidence{{
			ID:            "gpu-0",
			Interval:      interval(10, 20),
			ThrottleRatio: number(0.8),
			AffectedRanks: []string{"r0"},
		}}
		got, err := Diagnose(incident, SyntheticPolicy())
		if err != nil {
			t.Fatal(err)
		}
		if got.Diagnosis != DiagnosisGPU {
			t.Fatalf("diagnosis = %q, want GPU candidate", got.Diagnosis)
		}
	})

	t.Run("new rank skew", func(t *testing.T) {
		incident := testIncident()
		incident.Fault.RankStepP95MS = map[string]float64{"r0": 80, "r1": 10, "r2": 10, "r3": 10}
		got, err := Diagnose(incident, SyntheticPolicy())
		if err != nil {
			t.Fatal(err)
		}
		if got.Diagnosis != DiagnosisRankImbalance {
			t.Fatalf("diagnosis = %q, want rank-imbalance candidate", got.Diagnosis)
		}
	})
}

func TestDiagnoseRequiresTimeAndTopologyCorrelation(t *testing.T) {
	tests := []struct {
		name     string
		interval Interval
		ranks    []string
	}{
		{name: "non-overlapping interval", interval: interval(0, 10), ranks: []string{"r0", "r1"}},
		{name: "no related ranks", interval: interval(10, 20)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			incident := testIncident()
			incident.FaultLinks = []LinkEvidence{{
				ID:               "link-a",
				Interval:         test.interval,
				UtilizationRatio: number(0.96),
				RetryDelta:       number(4),
				AffectedRanks:    test.ranks,
			}}

			got, err := Diagnose(incident, SyntheticPolicy())
			if err != nil {
				t.Fatal(err)
			}
			if got.Diagnosis != DiagnosisUnattributed {
				t.Fatalf("diagnosis = %q, want abstention without aligned topology evidence", got.Diagnosis)
			}
		})
	}
}

func TestDiagnoseMarksConflictingCandidatesAmbiguous(t *testing.T) {
	incident := testIncident()
	incident.FaultLinks = []LinkEvidence{{
		ID:               "link-a",
		Interval:         interval(10, 20),
		UtilizationRatio: number(0.96),
		RetryDelta:       number(4),
		AffectedRanks:    []string{"r0", "r1"},
	}}
	incident.FaultGPUs = []GPUEvidence{{
		ID:            "gpu-0",
		Interval:      interval(10, 20),
		ThrottleRatio: number(0.8),
		AffectedRanks: []string{"r0"},
	}}

	got, err := Diagnose(incident, SyntheticPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if got.Diagnosis != DiagnosisAmbiguous || len(got.Candidates) != 2 {
		t.Fatalf("diagnosis = %q; candidates = %v, want ambiguity", got.Diagnosis, got.Candidates)
	}
}

func TestVerifyRecoveryRequiresSustainedPerformanceAndSignalRecovery(t *testing.T) {
	incident := testIncident()
	incident.FaultLinks = []LinkEvidence{{
		ID:               "link-a",
		Interval:         interval(10, 20),
		UtilizationRatio: number(0.96),
		RetryDelta:       number(4),
		DropDelta:        number(2),
		AffectedRanks:    []string{"r0", "r1"},
	}}
	policy := SyntheticPolicy()
	windows := recoveryWindows(0.4, 0, 0, 10.5)
	got, err := VerifyRecovery(incident, windows, policy)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Verified || !got.PerformanceRecovered || !got.SignalsRecovered {
		t.Fatalf("recovery not verified: %+v", got)
	}

	windows = recoveryWindows(0.4, 0, 0, 10.5)
	for i := range windows {
		windows[i].Links[0].DropDelta = number(2)
	}
	got, err = VerifyRecovery(incident, windows, policy)
	if err != nil {
		t.Fatal(err)
	}
	if got.Verified || got.SignalsRecovered {
		t.Fatalf("recovery should fail while drops remain elevated: %+v", got)
	}
}

func TestVerifyRecoveryRejectsShortOrMissingEvidence(t *testing.T) {
	incident := testIncident()
	incident.FaultLinks = []LinkEvidence{{
		ID:               "link-a",
		Interval:         interval(10, 20),
		UtilizationRatio: number(0.96),
		RetryDelta:       number(4),
		AffectedRanks:    []string{"r0", "r1"},
	}}
	policy := SyntheticPolicy()
	windows := recoveryWindows(0.4, 0, 0, 10.5)[:2]
	got, err := VerifyRecovery(incident, windows, policy)
	if err != nil {
		t.Fatal(err)
	}
	if got.Verified {
		t.Fatalf("short recovery was verified: %+v", got)
	}

	windows = recoveryWindows(0.4, 0, 0, 10.5)
	windows[1].Links = nil
	got, err = VerifyRecovery(incident, windows, policy)
	if err != nil {
		t.Fatal(err)
	}
	if got.Verified || got.SignalsRecovered {
		t.Fatalf("missing link telemetry must fail closed: %+v", got)
	}
}

func TestVerifyRecoveryDoesNotClearUnattributedCause(t *testing.T) {
	incident := testIncident()
	incident.FaultLinks = []LinkEvidence{{
		ID:               "link-a",
		Interval:         interval(10, 20),
		UtilizationRatio: number(0.96),
		RetryDelta:       number(0),
		AffectedRanks:    []string{"r0", "r1"},
	}}

	got, err := VerifyRecovery(incident, recoveryWindows(0.4, 0, 0, 10.5), SyntheticPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if !got.PerformanceRecovered || got.SignalsRecovered || got.Verified {
		t.Fatalf("unattributed fault must not be marked fully recovered: %+v", got)
	}
}

func TestDiagnoseRejectsInvalidTelemetryAndPolicy(t *testing.T) {
	incident := testIncident()
	incident.Fault.CollectiveP95MS = math.NaN()
	if _, err := Diagnose(incident, SyntheticPolicy()); err == nil {
		t.Fatal("expected invalid telemetry error")
	}
	incident = testIncident()
	policy := SyntheticPolicy()
	policy.MinIntervalOverlap = 0
	if _, err := Diagnose(incident, policy); err == nil {
		t.Fatal("expected invalid policy error")
	}
}

func recoveryWindows(utilization, retry, drops, latency float64) []RecoveryWindow {
	windows := make([]RecoveryWindow, 3)
	for i := range windows {
		start := 20 + i*10
		windows[i] = RecoveryWindow{
			Interval:        interval(start, start+10),
			CollectiveP95MS: latency,
			Links: []LinkEvidence{{
				ID:               "link-a",
				Interval:         interval(start, start+10),
				UtilizationRatio: number(utilization),
				RetryDelta:       number(retry),
				DropDelta:        number(drops),
			}},
		}
	}
	return windows
}

func interval(start, end int) Interval {
	return Interval{Start: epoch.Add(time.Duration(start) * time.Second), End: epoch.Add(time.Duration(end) * time.Second)}
}

func number(value float64) *float64 {
	return &value
}
func TestRankSkewMissesMajoritySlowRanks(t *testing.T) {
    incident := testIncident()

    incident.Baseline.RankStepP95MS = map[string]float64{
        "r0": 10, "r1": 10, "r2": 10,
        "r3": 10, "r4": 10, "r5": 10,
    }
    incident.Fault.RankStepP95MS = map[string]float64{
        "r0": 100, "r1": 100, "r2": 100,
        "r3": 100, "r4": 10, "r5": 10,
    }

    got, err := Diagnose(incident, SyntheticPolicy())
    if err != nil {
        t.Fatal(err)
    }
    if got.Diagnosis != DiagnosisRankImbalance {
        t.Fatalf("diagnosis = %q; want rank imbalance", got.Diagnosis)
    }
}
func TestUniformRankSlowdown(t *testing.T) {
    incident := testIncident()
    incident.Baseline.RankStepP95MS = map[string]float64{
        "r0": 10, "r1": 10, "r2": 10,
        "r3": 10, "r4": 10, "r5": 10,
    }
    incident.Fault.RankStepP95MS = map[string]float64{
        "r0": 100, "r1": 100, "r2": 100,
        "r3": 100, "r4": 100, "r5": 100,
    }

    got, err := Diagnose(incident, SyntheticPolicy())
    if err != nil {
        t.Fatal(err)
    }
    if got.Diagnosis != DiagnosisUnattributed {
        t.Fatalf("diagnosis = %q; want unattributed", got.Diagnosis)
    }
}
func TestSingleSeverelySlowRank(t *testing.T) {
    incident := testIncident()

    incident.Baseline.RankStepP95MS = map[string]float64{
        "r0": 10, "r1": 10, "r2": 10,
        "r3": 10, "r4": 10, "r5": 10,
    }
    incident.Fault.RankStepP95MS = map[string]float64{
        "r0": 100, "r1": 10, "r2": 10,
        "r3": 10, "r4": 10, "r5": 10,
    }

    got, err := Diagnose(incident, SyntheticPolicy())
    if err != nil {
        t.Fatal(err)
    }
    if got.Diagnosis != DiagnosisRankImbalance {
        t.Fatalf("diagnosis = %q; want rank imbalance", got.Diagnosis)
    }
}