package gpureliability

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

type Diagnosis string

const (
	DiagnosisNoDegradation Diagnosis = "no_collective_degradation"
	DiagnosisNetwork       Diagnosis = "network_congestion_candidate"
	DiagnosisGPU           Diagnosis = "gpu_throttling_candidate"
	DiagnosisRankImbalance Diagnosis = "rank_imbalance_candidate"
	DiagnosisUnattributed  Diagnosis = "collective_degraded_unattributed"
	DiagnosisAmbiguous     Diagnosis = "multiple_candidate_causes"
)

type Confidence string

const (
	ConfidenceNone         Confidence = "none"
	ConfidenceSymptomOnly  Confidence = "symptom_only"
	ConfidenceSuggestive   Confidence = "suggestive"
	ConfidenceCorroborated Confidence = "corroborated_candidate"
)

type Interval struct {
	Start time.Time
	End   time.Time
}

type JobWindow struct {
	Interval
	CollectiveP95MS float64
	RankStepP95MS   map[string]float64
}

type LinkEvidence struct {
	ID               string
	Interval         Interval
	UtilizationRatio *float64
	RetryDelta       *float64
	DropDelta        *float64
	AffectedRanks    []string
}

type GPUEvidence struct {
	ID            string
	Interval      Interval
	ThrottleRatio *float64
	AffectedRanks []string
}

type Incident struct {
	JobID      string
	Baseline   JobWindow
	Fault      JobWindow
	FaultLinks []LinkEvidence
	FaultGPUs  []GPUEvidence
}

type Policy struct {
	CollectiveRegressionRatio float64
	LinkUtilizationHigh       float64
	LinkErrorDelta            float64
	GPUThrottleRatio          float64
	RankSkewRatio             float64
	MinCorrelatedRanks        int
	MinIntervalOverlap        float64
	RecoveryLatencyRatio      float64
	RecoverySustain           time.Duration
	RecoveryMaxGap            time.Duration
	MinRecoveryWindows        int
}

// SyntheticPolicy is a reproducible fixture policy, not a production threshold set.
func SyntheticPolicy() Policy {
	return Policy{
		CollectiveRegressionRatio: 1.5,
		LinkUtilizationHigh:       0.85,
		LinkErrorDelta:            1,
		GPUThrottleRatio:          0.2,
		RankSkewRatio:             1.5,
		MinCorrelatedRanks:        2,
		MinIntervalOverlap:        0.8,
		RecoveryLatencyRatio:      1.1,
		RecoverySustain:           30 * time.Second,
		RecoveryMaxGap:            5 * time.Second,
		MinRecoveryWindows:        3,
	}
}

type Result struct {
	Diagnosis          Diagnosis
	Confidence         Confidence
	Candidates         []Diagnosis
	CorrelatedEntities []string
	Findings           []Finding
	Notes              []string
}

type Finding struct {
	Signal    string
	EntityID  string
	Value     float64
	Threshold float64
	Unit      string
	Interval  Interval
}

type RecoveryWindow struct {
	Interval
	CollectiveP95MS float64
	RankStepP95MS   map[string]float64
	Links           []LinkEvidence
	GPUs            []GPUEvidence
}

type RecoveryResult struct {
	PerformanceRecovered bool
	SignalsRecovered     bool
	Verified             bool
	Reasons              []string
}

func Diagnose(incident Incident, policy Policy) (Result, error) {
	if err := validatePolicy(policy); err != nil {
		return Result{}, err
	}
	if err := validateIncident(incident); err != nil {
		return Result{}, err
	}

	result := Result{
		Diagnosis:  DiagnosisNoDegradation,
		Confidence: ConfidenceNone,
		Findings: []Finding{
			{Signal: "collective_p95_ms", EntityID: incident.JobID, Value: incident.Baseline.CollectiveP95MS, Threshold: incident.Baseline.CollectiveP95MS * policy.CollectiveRegressionRatio, Unit: "ms", Interval: incident.Baseline.Interval},
			{Signal: "collective_p95_ms", EntityID: incident.JobID, Value: incident.Fault.CollectiveP95MS, Threshold: incident.Baseline.CollectiveP95MS * policy.CollectiveRegressionRatio, Unit: "ms", Interval: incident.Fault.Interval},
		},
	}
	if incident.Fault.CollectiveP95MS < incident.Baseline.CollectiveP95MS*policy.CollectiveRegressionRatio {
		result.Notes = []string{"fault collective p95 is below the configured regression ratio"}
		return result, nil
	}

	candidates := make([]Diagnosis, 0, 3)
	entities := make(map[string]struct{})

	for _, link := range incident.FaultLinks {
		if !isNetworkCandidate(link, incident, policy) {
			continue
		}
		ranks := relatedRanks(link.AffectedRanks, incident.Fault.RankStepP95MS)
		candidates = appendUnique(candidates, DiagnosisNetwork)
		entities["link:"+link.ID] = struct{}{}
		result.Findings = append(result.Findings, Finding{
			Signal: "link_utilization_ratio", EntityID: link.ID, Value: *link.UtilizationRatio,
			Threshold: policy.LinkUtilizationHigh, Unit: "ratio", Interval: link.Interval,
		})
		if link.RetryDelta != nil && *link.RetryDelta >= policy.LinkErrorDelta {
			result.Findings = append(result.Findings, Finding{
				Signal: "link_retry_delta", EntityID: link.ID, Value: *link.RetryDelta,
				Threshold: policy.LinkErrorDelta, Unit: "count", Interval: link.Interval,
			})
		}
		if link.DropDelta != nil && *link.DropDelta >= policy.LinkErrorDelta {
			result.Findings = append(result.Findings, Finding{
				Signal: "link_drop_delta", EntityID: link.ID, Value: *link.DropDelta,
				Threshold: policy.LinkErrorDelta, Unit: "count", Interval: link.Interval,
			})
		}
		result.Findings = append(result.Findings, Finding{
			Signal: "affected_rank_count", EntityID: link.ID, Value: float64(len(ranks)),
			Threshold: float64(policy.MinCorrelatedRanks), Unit: "count", Interval: link.Interval,
		})
	}

	for _, gpu := range incident.FaultGPUs {
		if gpu.ThrottleRatio == nil || *gpu.ThrottleRatio < policy.GPUThrottleRatio ||
			!overlapsEnough(incident.Fault.Interval, gpu.Interval, policy.MinIntervalOverlap) {
			continue
		}
		ranks := relatedRanks(gpu.AffectedRanks, incident.Fault.RankStepP95MS)
		if len(ranks) == 0 {
			continue
		}
		candidates = appendUnique(candidates, DiagnosisGPU)
		entities["gpu:"+gpu.ID] = struct{}{}
		result.Findings = append(result.Findings, Finding{
			Signal: "gpu_throttle_ratio", EntityID: gpu.ID, Value: *gpu.ThrottleRatio,
			Threshold: policy.GPUThrottleRatio, Unit: "ratio", Interval: gpu.Interval,
		})
		result.Findings = append(result.Findings, Finding{
			Signal: "affected_rank_count", EntityID: gpu.ID, Value: float64(len(ranks)),
			Threshold: 1, Unit: "count", Interval: gpu.Interval,
		})
	}

	if hasNewRankImbalance(incident, policy) {
		candidates = appendUnique(candidates, DiagnosisRankImbalance)
		entities["rank:collective"] = struct{}{}
		ranks := commonRankIDs(incident.Baseline.RankStepP95MS, incident.Fault.RankStepP95MS)
		baselineValues := make([]float64, 0, len(ranks))
		faultValues := make([]float64, 0, len(ranks))
		for _, rank := range ranks {
			baselineValues = append(baselineValues, incident.Baseline.RankStepP95MS[rank])
			faultValues = append(faultValues, incident.Fault.RankStepP95MS[rank])
		}
		result.Findings = append(result.Findings,
			Finding{Signal: "rank_step_skew_ratio", EntityID: incident.JobID, Value: rankSkew(baselineValues), Threshold: policy.RankSkewRatio, Unit: "ratio", Interval: incident.Baseline.Interval},
			Finding{Signal: "rank_step_skew_ratio", EntityID: incident.JobID, Value: rankSkew(faultValues), Threshold: policy.RankSkewRatio, Unit: "ratio", Interval: incident.Fault.Interval},
		)
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i] < candidates[j] })
	sort.Slice(result.Findings, func(i, j int) bool {
		if result.Findings[i].EntityID == result.Findings[j].EntityID {
			if result.Findings[i].Signal == result.Findings[j].Signal {
				return result.Findings[i].Interval.Start.Before(result.Findings[j].Interval.Start)
			}
			return result.Findings[i].Signal < result.Findings[j].Signal
		}
		return result.Findings[i].EntityID < result.Findings[j].EntityID
	})
	result.Candidates = candidates
	result.CorrelatedEntities = sortedKeys(entities)
	result.Notes = make([]string, 0, 2)

	switch len(candidates) {
	case 0:
		result.Diagnosis = DiagnosisUnattributed
		result.Confidence = ConfidenceSymptomOnly
		result.Notes = append(result.Notes, "collective degradation has no corroborating cause in the supplied telemetry")
	case 1:
		result.Diagnosis = candidates[0]
		if candidates[0] == DiagnosisNetwork {
			result.Confidence = ConfidenceCorroborated
		} else {
			result.Confidence = ConfidenceSuggestive
		}
	default:
		result.Diagnosis = DiagnosisAmbiguous
		result.Confidence = ConfidenceSuggestive
		result.Notes = append(result.Notes, "multiple candidate signals are present; attribution is ambiguous")
	}
	sort.Strings(result.Notes)
	return result, nil
}

func VerifyRecovery(incident Incident, windows []RecoveryWindow, policy Policy) (RecoveryResult, error) {
	diagnosis, err := Diagnose(incident, policy)
	if err != nil {
		return RecoveryResult{}, err
	}
	if diagnosis.Diagnosis == DiagnosisNoDegradation {
		return RecoveryResult{Reasons: []string{"fault phase has no degraded collective to verify"}}, nil
	}
	if len(windows) < policy.MinRecoveryWindows {
		return RecoveryResult{
			Reasons: []string{fmt.Sprintf("need at least %d recovery windows; got %d", policy.MinRecoveryWindows, len(windows))},
		}, nil
	}
	for i := range windows {
		if err := validateRecoveryWindow(windows[i]); err != nil {
			return RecoveryResult{}, fmt.Errorf("recovery window %d: %w", i, err)
		}
		if !windows[i].Start.Before(windows[i].End) || (i > 0 && windows[i].Start.Before(windows[i-1].End)) {
			return RecoveryResult{}, errors.New("recovery windows must be ordered and non-overlapping")
		}
		if i > 0 && windows[i].Start.Sub(windows[i-1].End) > policy.RecoveryMaxGap {
			return RecoveryResult{Reasons: []string{"recovery telemetry gap exceeds policy"}}, nil
		}
	}
	if windows[0].Start.Before(incident.Fault.End) {
		return RecoveryResult{}, errors.New("recovery windows must begin after the fault interval")
	}
	if windows[len(windows)-1].End.Sub(windows[0].Start) < policy.RecoverySustain {
		return RecoveryResult{Reasons: []string{"recovery was not observed for the required sustained duration"}}, nil
	}

	recovery := RecoveryResult{PerformanceRecovered: true, SignalsRecovered: true}
	for i, window := range windows {
		if window.CollectiveP95MS > incident.Baseline.CollectiveP95MS*policy.RecoveryLatencyRatio {
			recovery.PerformanceRecovered = false
			recovery.Reasons = append(recovery.Reasons, fmt.Sprintf("window %d collective p95 remains above the recovery limit", i))
		}
	}
	if !recovery.PerformanceRecovered {
		recovery.SignalsRecovered = false
		return recovery, nil
	}
	if diagnosis.Diagnosis == DiagnosisUnattributed || diagnosis.Diagnosis == DiagnosisNoDegradation || len(diagnosis.Candidates) == 0 {
		recovery.SignalsRecovered = false
		recovery.Reasons = append(recovery.Reasons, "performance recovered, but no cause-specific signal is available to verify")
		return recovery, nil
	}

	for _, candidate := range diagnosis.Candidates {
		switch candidate {
		case DiagnosisNetwork:
			if !verifyNetworkRecovery(incident, windows, policy, &recovery) {
				recovery.SignalsRecovered = false
			}
		case DiagnosisGPU:
			if !verifyGPURecovery(incident, windows, policy, &recovery) {
				recovery.SignalsRecovered = false
			}
		case DiagnosisRankImbalance:
			if !verifyRankRecovery(incident, windows, policy, &recovery) {
				recovery.SignalsRecovered = false
			}
		}
	}
	recovery.Verified = recovery.PerformanceRecovered && recovery.SignalsRecovered
	if recovery.Verified {
		recovery.Reasons = []string{"collective performance and all implicated signals returned to policy limits for the sustained window"}
	}
	sort.Strings(recovery.Reasons)
	return recovery, nil
}

func verifyNetworkRecovery(incident Incident, windows []RecoveryWindow, policy Policy, result *RecoveryResult) bool {
	ok := true
	for _, faultLink := range incident.FaultLinks {
		if !isNetworkCandidate(faultLink, incident, policy) {
			continue
		}
		for i, window := range windows {
			link, found := findLink(window.Links, faultLink.ID)
			if !found || !overlapsEnough(window.Interval, link.Interval, policy.MinIntervalOverlap) ||
				link.UtilizationRatio == nil || *link.UtilizationRatio >= policy.LinkUtilizationHigh {
				result.Reasons = append(result.Reasons, fmt.Sprintf("window %d lacks recovered utilization telemetry for link %s", i, faultLink.ID))
				ok = false
				continue
			}
			if faultLink.RetryDelta != nil && *faultLink.RetryDelta >= policy.LinkErrorDelta &&
				(link.RetryDelta == nil || *link.RetryDelta >= policy.LinkErrorDelta) {
				result.Reasons = append(result.Reasons, fmt.Sprintf("window %d retry errors remain elevated or unobserved on link %s", i, faultLink.ID))
				ok = false
			}
			if faultLink.DropDelta != nil && *faultLink.DropDelta >= policy.LinkErrorDelta &&
				(link.DropDelta == nil || *link.DropDelta >= policy.LinkErrorDelta) {
				result.Reasons = append(result.Reasons, fmt.Sprintf("window %d drop errors remain elevated or unobserved on link %s", i, faultLink.ID))
				ok = false
			}
		}
	}
	return ok
}

func verifyGPURecovery(incident Incident, windows []RecoveryWindow, policy Policy, result *RecoveryResult) bool {
	ok := true
	for _, faultGPU := range incident.FaultGPUs {
		if faultGPU.ThrottleRatio == nil || *faultGPU.ThrottleRatio < policy.GPUThrottleRatio ||
			!overlapsEnough(incident.Fault.Interval, faultGPU.Interval, policy.MinIntervalOverlap) {
			continue
		}
		for i, window := range windows {
			gpu, found := findGPU(window.GPUs, faultGPU.ID)
			if !found || !overlapsEnough(window.Interval, gpu.Interval, policy.MinIntervalOverlap) ||
				gpu.ThrottleRatio == nil || *gpu.ThrottleRatio >= policy.GPUThrottleRatio {
				result.Reasons = append(result.Reasons, fmt.Sprintf("window %d lacks recovered throttle telemetry for GPU %s", i, faultGPU.ID))
				ok = false
			}
		}
	}
	return ok
}

func verifyRankRecovery(incident Incident, windows []RecoveryWindow, policy Policy, result *RecoveryResult) bool {
	ok := true
	ranks := commonRankIDs(incident.Baseline.RankStepP95MS, incident.Fault.RankStepP95MS)
	for i, window := range windows {
		values := make([]float64, 0, len(ranks))
		for _, rank := range ranks {
			value, found := window.RankStepP95MS[rank]
			if !found || !finite(value) || value <= 0 {
				result.Reasons = append(result.Reasons, fmt.Sprintf("window %d lacks rank-step telemetry for rank %s", i, rank))
				ok = false
				continue
			}
			values = append(values, value)
		}
		if len(values) != len(ranks) || rankSkew(values) >= policy.RankSkewRatio {
			result.Reasons = append(result.Reasons, fmt.Sprintf("window %d rank-step skew remains elevated or unobserved", i))
			ok = false
		}
	}
	return ok
}

func validateIncident(incident Incident) error {
	if strings.TrimSpace(incident.JobID) == "" {
		return errors.New("job ID is required")
	}
	windows := []struct {
		name   string
		window JobWindow
	}{
		{name: "baseline", window: incident.Baseline},
		{name: "fault", window: incident.Fault},
	}
	for _, entry := range windows {
		name, window := entry.name, entry.window
		if err := validateInterval(window.Interval); err != nil {
			return fmt.Errorf("%s window: %w", name, err)
		}
		if !finite(window.CollectiveP95MS) || window.CollectiveP95MS <= 0 {
			return fmt.Errorf("%s collective p95 must be finite and positive", name)
		}
		for rank, value := range window.RankStepP95MS {
			if strings.TrimSpace(rank) == "" || !finite(value) || value <= 0 {
				return fmt.Errorf("%s contains invalid rank-step telemetry", name)
			}
		}
	}
	if incident.Baseline.End.After(incident.Fault.Start) {
		return errors.New("baseline and fault windows must be chronological and non-overlapping")
	}
	seenLinks := make(map[string]struct{}, len(incident.FaultLinks))
	for _, link := range incident.FaultLinks {
		if strings.TrimSpace(link.ID) == "" {
			return errors.New("link ID is required")
		}
		if _, exists := seenLinks[link.ID]; exists {
			return fmt.Errorf("duplicate fault link %q", link.ID)
		}
		seenLinks[link.ID] = struct{}{}
		if err := validateInterval(link.Interval); err != nil {
			return fmt.Errorf("link %s: %w", link.ID, err)
		}
		if link.UtilizationRatio != nil && (!finite(*link.UtilizationRatio) || *link.UtilizationRatio < 0 || *link.UtilizationRatio > 1) {
			return fmt.Errorf("link %s utilization must be between 0 and 1", link.ID)
		}
		if err := validateOptionalCounter(link.RetryDelta); err != nil {
			return fmt.Errorf("link %s retry delta: %w", link.ID, err)
		}
		if err := validateOptionalCounter(link.DropDelta); err != nil {
			return fmt.Errorf("link %s drop delta: %w", link.ID, err)
		}
		if link.UtilizationRatio == nil && link.RetryDelta == nil && link.DropDelta == nil {
			return fmt.Errorf("link %s has no measurements", link.ID)
		}
		if err := validateRelatedRanks(link.AffectedRanks, incident.Fault.RankStepP95MS); err != nil {
			return fmt.Errorf("link %s: %w", link.ID, err)
		}
	}
	seenGPUs := make(map[string]struct{}, len(incident.FaultGPUs))
	for _, gpu := range incident.FaultGPUs {
		if strings.TrimSpace(gpu.ID) == "" {
			return errors.New("GPU ID is required")
		}
		if _, exists := seenGPUs[gpu.ID]; exists {
			return fmt.Errorf("duplicate fault GPU %q", gpu.ID)
		}
		seenGPUs[gpu.ID] = struct{}{}
		if err := validateInterval(gpu.Interval); err != nil {
			return fmt.Errorf("GPU %s: %w", gpu.ID, err)
		}
		if gpu.ThrottleRatio == nil || !finite(*gpu.ThrottleRatio) || *gpu.ThrottleRatio < 0 || *gpu.ThrottleRatio > 1 {
			return fmt.Errorf("GPU %s throttle ratio must be present and between 0 and 1", gpu.ID)
		}
		if err := validateRelatedRanks(gpu.AffectedRanks, incident.Fault.RankStepP95MS); err != nil {
			return fmt.Errorf("GPU %s: %w", gpu.ID, err)
		}
	}
	return nil
}

func validateRecoveryWindow(window RecoveryWindow) error {
	if err := validateInterval(window.Interval); err != nil {
		return err
	}
	if !finite(window.CollectiveP95MS) || window.CollectiveP95MS <= 0 {
		return errors.New("collective p95 must be finite and positive")
	}
	for rank, value := range window.RankStepP95MS {
		if strings.TrimSpace(rank) == "" || !finite(value) || value <= 0 {
			return errors.New("contains invalid rank-step telemetry")
		}
	}
	seenLinks := make(map[string]struct{}, len(window.Links))
	for _, link := range window.Links {
		if strings.TrimSpace(link.ID) == "" {
			return errors.New("link ID is required")
		}
		if _, exists := seenLinks[link.ID]; exists {
			return fmt.Errorf("duplicate link %q", link.ID)
		}
		seenLinks[link.ID] = struct{}{}
		if err := validateInterval(link.Interval); err != nil {
			return fmt.Errorf("link %s: %w", link.ID, err)
		}
		if link.UtilizationRatio != nil && (!finite(*link.UtilizationRatio) || *link.UtilizationRatio < 0 || *link.UtilizationRatio > 1) {
			return fmt.Errorf("link %s utilization must be between 0 and 1", link.ID)
		}
		if err := validateOptionalCounter(link.RetryDelta); err != nil {
			return fmt.Errorf("link %s retry delta: %w", link.ID, err)
		}
		if err := validateOptionalCounter(link.DropDelta); err != nil {
			return fmt.Errorf("link %s drop delta: %w", link.ID, err)
		}
	}
	seenGPUs := make(map[string]struct{}, len(window.GPUs))
	for _, gpu := range window.GPUs {
		if strings.TrimSpace(gpu.ID) == "" {
			return errors.New("GPU ID is required")
		}
		if _, exists := seenGPUs[gpu.ID]; exists {
			return fmt.Errorf("duplicate GPU %q", gpu.ID)
		}
		seenGPUs[gpu.ID] = struct{}{}
		if gpu.ThrottleRatio != nil && (!finite(*gpu.ThrottleRatio) || *gpu.ThrottleRatio < 0 || *gpu.ThrottleRatio > 1) {
			return fmt.Errorf("GPU %s throttle ratio must be between 0 and 1", gpu.ID)
		}
		if err := validateInterval(gpu.Interval); err != nil {
			return fmt.Errorf("GPU %s: %w", gpu.ID, err)
		}
	}
	return nil
}

func validatePolicy(policy Policy) error {
	if !finite(policy.CollectiveRegressionRatio) || policy.CollectiveRegressionRatio <= 1 ||
		!finite(policy.LinkUtilizationHigh) || policy.LinkUtilizationHigh <= 0 || policy.LinkUtilizationHigh > 1 ||
		!finite(policy.LinkErrorDelta) || policy.LinkErrorDelta <= 0 ||
		!finite(policy.GPUThrottleRatio) || policy.GPUThrottleRatio <= 0 || policy.GPUThrottleRatio > 1 ||
		!finite(policy.RankSkewRatio) || policy.RankSkewRatio <= 1 ||
		policy.MinCorrelatedRanks < 2 ||
		!finite(policy.MinIntervalOverlap) || policy.MinIntervalOverlap <= 0 || policy.MinIntervalOverlap > 1 ||
		!finite(policy.RecoveryLatencyRatio) || policy.RecoveryLatencyRatio <= 1 ||
		policy.RecoverySustain <= 0 || policy.RecoveryMaxGap < 0 || policy.MinRecoveryWindows < 2 {
		return errors.New("invalid diagnostic policy")
	}
	return nil
}

func validateInterval(interval Interval) error {
	if interval.Start.IsZero() || interval.End.IsZero() || !interval.Start.Before(interval.End) {
		return errors.New("interval must have non-zero start before end")
	}
	return nil
}

func validateOptionalCounter(value *float64) error {
	if value != nil && (!finite(*value) || *value < 0) {
		return errors.New("must be finite and non-negative")
	}
	return nil
}

func validateRelatedRanks(ranks []string, measured map[string]float64) error {
	seen := make(map[string]struct{}, len(ranks))
	for _, rank := range ranks {
		if strings.TrimSpace(rank) == "" {
			return errors.New("related rank ID is empty")
		}
		if _, exists := seen[rank]; exists {
			return fmt.Errorf("duplicate related rank %q", rank)
		}
		if _, exists := measured[rank]; !exists {
			return fmt.Errorf("related rank %q has no job-window measurement", rank)
		}
		seen[rank] = struct{}{}
	}
	return nil
}

func hasElevatedLinkErrors(link LinkEvidence, threshold float64) bool {
	return (link.RetryDelta != nil && *link.RetryDelta >= threshold) ||
		(link.DropDelta != nil && *link.DropDelta >= threshold)
}

func isNetworkCandidate(link LinkEvidence, incident Incident, policy Policy) bool {
	return overlapsEnough(incident.Fault.Interval, link.Interval, policy.MinIntervalOverlap) &&
		link.UtilizationRatio != nil && *link.UtilizationRatio >= policy.LinkUtilizationHigh &&
		hasElevatedLinkErrors(link, policy.LinkErrorDelta) &&
		len(relatedRanks(link.AffectedRanks, incident.Fault.RankStepP95MS)) >= policy.MinCorrelatedRanks
}

func hasNewRankImbalance(incident Incident, policy Policy) bool {
	ranks := commonRankIDs(
		incident.Baseline.RankStepP95MS,
		incident.Fault.RankStepP95MS,
	)
	if len(ranks) < policy.MinCorrelatedRanks {
		return false
	}

	ratios := make([]float64, 0, len(ranks))
	for _, rank := range ranks {
		baseline := incident.Baseline.RankStepP95MS[rank]
		fault := incident.Fault.RankStepP95MS[rank]

		if !finite(baseline) || !finite(fault) ||
			baseline <= 0 || fault <= 0 {
			return false
		}
		ratio := fault / baseline
		if !finite(ratio) {
			return false
		}
		ratios = append(ratios, ratio)
	}

	return rankSpread(ratios) >= policy.RankSkewRatio
}

func rankSpread(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	min, max := values[0], values[0]
	for _, v := range values[1:] {
		if v < min {
			min = v
		}
		if v > max {
			max = v
		}
	}
	if min <= 0 || !finite(min) || !finite(max) {
		return 0
	}
	return max / min
}

func rankSkew(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}

	min, max := values[0], values[0]
	for _, value := range values[1:] {
		if value < min {
			min = value
		}
		if value > max {
			max = value
		}
	}

	if min <= 0 || !finite(min) || !finite(max) {
		return 0
	}
	return max / min
}

func commonRankIDs(left, right map[string]float64) []string {
	ranks := make([]string, 0, len(left))
	for rank := range left {
		if _, ok := right[rank]; ok {
			ranks = append(ranks, rank)
		}
	}
	sort.Strings(ranks)
	return ranks
}

func relatedRanks(ranks []string, measured map[string]float64) []string {
	result := make([]string, 0, len(ranks))
	for _, rank := range ranks {
		if _, ok := measured[rank]; ok {
			result = append(result, rank)
		}
	}
	sort.Strings(result)
	return result
}

func overlapsEnough(left, right Interval, minimum float64) bool {
	start := left.Start
	if right.Start.After(start) {
		start = right.Start
	}
	end := left.End
	if right.End.Before(end) {
		end = right.End
	}
	if !start.Before(end) {
		return false
	}
	overlap := end.Sub(start)
	shorter := left.End.Sub(left.Start)
	if other := right.End.Sub(right.Start); other < shorter {
		shorter = other
	}
	return float64(overlap)/float64(shorter) >= minimum
}

func findLink(links []LinkEvidence, id string) (LinkEvidence, bool) {
	for _, link := range links {
		if link.ID == id {
			return link, true
		}
	}
	return LinkEvidence{}, false
}

func findGPU(gpus []GPUEvidence, id string) (GPUEvidence, bool) {
	for _, gpu := range gpus {
		if gpu.ID == id {
			return gpu, true
		}
	}
	return GPUEvidence{}, false
}

func appendUnique(values []Diagnosis, value Diagnosis) []Diagnosis {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func sortedKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}
