# GPU reliability research foundation

**Status:** isolated research prototype; every test observation is synthetic. No GPU, CUDA, NCCL, NIC, or cluster telemetry was available in the implementation environment. Nothing here is connected to CivicAI's production services.

## Repository fit and boundary

CivicAI is a Go ingestion gateway and Python public-sector document workflow with a frontend, databases, and audit pipeline. It has no GPU workload execution path or GPU telemetry collector. This work lives under `research/gpu-reliability/` and `schema/`; it changes no application code, dependencies, API, deployment, or production schema. The root Go module includes the prototype in normal Go package tests.

The worktree contained pre-existing edits to `docs/GIT_GOTCHAS.md` and an untracked file named `t -q`. Both were left unchanged.

## Evidence ledger

### Established technical facts

- NCCL has a live RAS subsystem (documented since NCCL 2.24) that provides a job-wide view and helps find unresponsive processes, rank/communicator anomalies, hangs, and crashes. Its documentation describes it as a way to narrow suspected causes, not a replacement for system logs or interactive diagnosis. [NCCL RAS](https://docs.nvidia.com/deeplearning/nccl/user-guide/docs/troubleshooting/ras.html)
- Current NCCL troubleshooting docs describe built-in diagnostics (NCCL 2.31): passive rank/configuration checks and active communication-path checks, including P2P and an InfiniBand bandwidth test. They are informational and do not abort communicator initialization. [NCCL diagnostics](https://docs.nvidia.com/deeplearning/nccl/user-guide/docs/troubleshooting/diagnostics.html)
- NCCL's networking guide recommends checking link state/rate, bandwidth and latency, RDMA retransmission/error counters, and RoCE NIC/switch congestion counters such as PFC, ECN, CNP, and queue drops. It cautions that high or unstable latency and throughput are clues, not conclusive attribution. [NCCL networking troubleshooting](https://docs.nvidia.com/deeplearning/nccl/user-guide/docs/troubleshooting/networking_troubleshooting.html)
- NCCL's GPU guide covers GPU-to-GPU and GPU-to-NIC paths, P2P, GPUDirect RDMA, IOMMU/ACS, and PCI topology. It documents cases where a path/configuration issue can cause poor performance, hangs, or misleading application-level symptoms. [NCCL GPU troubleshooting](https://docs.nvidia.com/deeplearning/nccl/user-guide/docs/troubleshooting/gpu_troubleshooting.html)
- `nccl-tests` tests collective correctness and performance and supports per-iteration timing summaries; it is a useful controlled experiment tool, not a continuous root-cause service. [NCCL Tests](https://github.com/NVIDIA/nccl-tests) and [performance metrics](https://github.com/NVIDIA/nccl-tests/blob/master/doc/PERFORMANCE.md)
- DCGM provides GPU field watches, active health checks, job statistics, topology and diagnostics, with groups intended to align with scheduler/job GPU allocations. [DCGM feature overview](https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/feature-overview.html)
- In multi-rank collectives, a slow rank can delay peers. NCCL RAS documentation explicitly warns that rank operation-count differences can reflect normal progress or workload imbalance and should be interpreted across repeated queries and with workload experience. This makes a collective slowdown alone an unreliable root-cause label. [NCCL RAS](https://docs.nvidia.com/deeplearning/nccl/user-guide/docs/troubleshooting/ras.html)

### Hypotheses to test, not claims

- Joining collective tail latency, rank progress, GPU health, NIC/RDMA counters, and the actual job-to-topology mapping in the same time windows may reduce time-to-localize faults that span existing tool boundaries.
- Corroboration and explicit abstention may reduce false remediation compared with threshold alarms on utilization or collective latency alone.
- Sustained post-intervention checks of both workload performance and the implicated infrastructure signals may reduce premature job restart/requeue and wasted accelerator time.

These are research hypotheses. No comparative measurement, user study, production dataset, customer evidence, or reliability improvement is claimed.

### Unknowns

- Whether scheduler identity, rank-to-GPU mapping, NIC/link routing, and switch counters can be joined with sufficiently accurate clocks and access control in a real cluster.
- Which signals are consistently exposed across vendors, NIC generations, fabric types, drivers, and scheduler configurations; units and counter-reset semantics need per-adapter validation.
- Whether a causal label can beat NCCL RAS/diagnostics, DCGM, fabric tooling, and established operator workflows on time-to-correct-diagnosis without raising false positives.
- Whether safe recovery verification changes job retry decisions or reduces wasted accelerator time after accounting for failed restarts, queue delay, checkpoint cost, and lost work.

## Control-point assessment

The defensible candidate is **cross-layer correlation plus conservative recovery evidence**, not another dashboard, GPU health monitor, NCCL test suite, or automatic restart controller. Existing tools already cover substantial local diagnostics. The potentially useful gap is an evidence-preserving join across job/rank identity, collective behavior, device/NIC telemetry, and topology, followed by sustained verification. The value is not established and may disappear if cluster observability platforms already provide that join or if operators can localize faults as quickly with current tools.

### Observe → Correlate → Diagnose → Decide → Verify

1. **Observe:** read-only, least-privilege adapters export normalized observations. Keep original vendor metric name, source/version, unit, quality, timestamps, and job/entity IDs. Do not write device configuration or issue commands.
2. **Correlate:** join by experiment/job, topology snapshot, entity relationships, and overlapping measurement windows; preserve gaps, stale data, clock uncertainty, counter resets, and mapping version. Missing evidence is not healthy evidence.
3. **Diagnose:** compare workload-matched baseline and fault windows. Require independent indicators and a topology link between affected ranks and the suspect device/link. Return candidate causes plus evidence, or abstain/mark ambiguous.
4. **Decide:** initially produce an operator-facing evidence bundle only. No automated NCCL environment changes, device reset, job kill/requeue, or CivicAI production action. Any later actuation requires separate authorization, policy, rollback, and human approval.
5. **Verify:** after a human-directed intervention, require collective performance and the implicated signals to remain within workload-specific limits across contiguous, sufficiently long windows. A single good sample is not recovery.

### Event contract and adapters

[`../../schema/gpu_reliability_observation.schema.json`](../../schema/gpu_reliability_observation.schema.json) defines the v0.1 JSON event envelope: experiment/job/phase, sample window, scope/entity, metric/unit/value, related topology entities, adapter provenance, and data quality. It is intentionally not an OpenTelemetry or vendor-specific contract. Adapter mappings should preserve source field names and counter semantics rather than imply universal equivalence. The current schema is a research contract, not a live exporter.

The Go prototype consumes explicitly aggregated `Incident` windows, not the schema directly. A future adapter must validate and aggregate raw observations before invoking it; that ingestion/normalization layer is not implemented here.

### Diagnostic kernel

[`diagnosis.go`](./diagnosis.go) compares baseline/fault collective p95, time-overlapping link utilization and error deltas joined to affected ranks, GPU throttle evidence joined to ranks, and change in rank-step skew. It requires *both* high link utilization and an increasing retry/drop signal for the network candidate. A utilization-only alarm is not a congestion diagnosis. Multiple candidates produce an ambiguous result; no corroboration produces an unattributed symptom. Network corroboration is still a candidate, not proof of cause. Results retain observed values, thresholds, units, entity IDs, and windows; the confidence labels are categorical and uncalibrated, not probabilities.

`SyntheticPolicy()` exists only to make the fixtures repeatable. Its ratios are arbitrary test values, not recommended thresholds. Real thresholds require workload-specific baselines, sensor semantics, controlled experiments, and calibrated false-positive costs.

Recovery verification requires sustained recovery windows with no gap above the configured bound, collective p95 within the baseline policy, and return of the implicated network/GPU/rank signals to policy limits. An unattributed symptom cannot be marked fully verified because the causal signals are unknown. This is a conservative test oracle, not authorization to retry or repair a job.

### Outcome measures

- **Detection quality:** fault-family precision/recall, top-k attribution, abstention rate, and false-positive rate on blinded repeated trials; report uncertainty intervals.
- **Operational value:** elapsed time from first measurable degradation to correct localization and approved action, versus the existing-tool/operator workflow.
- **Recovery quality:** fraction of interventions whose implicated signals and workload performance remain recovered for the pre-registered sustain interval; count premature recovery declarations and unnecessary restarts.
- **Wasted accelerator compute:** sum (without overlap) GPU-seconds consumed while a job is stalled/failed and GPU-seconds spent recomputing work discarded after its last durable checkpoint, divided by 3,600. Report queue delay and checkpoint/restart overhead separately; queue time is not GPU-hours. Compare both total and per-job values against the control workflow. This is a proposed measurement definition, not an observed saving.

## Reproducible synthetic experiment

All records are constructed in Go tests and are **simulated**. They are not captured from a GPU, NCCL, a NIC, or a customer cluster.

From the repository root, run:

```bash
go test ./research/gpu-reliability -count=1
go test ./research/gpu-reliability -run 'TestDiagnose|TestVerifyRecovery' -count=1 -v
```

The test cases exercise: time-aligned network congestion with shared-rank topology evidence; high utilization without error counters (must abstain); GPU throttle; newly emerging rank skew; non-overlapping symptom signals; competing candidate causes; sustained recovery; persistently elevated error counters; missing recovery samples; and invalid telemetry/policy. Fixed timestamps and fixed values make the outcomes deterministic.

## Hardware experiment with highest information value

Before any online diagnosis claim, run a paired, randomized fault-injection study on a multi-node cluster with a stable workload:

1. Capture a healthy baseline with fixed model, batch/sequence sizes, rank placement, NCCL/CUDA/driver versions, GPU/NIC topology, and clock/power policy. Repeat `nccl-tests` collectives and the actual workload; retain per-iteration latency/bandwidth and per-rank step timings.
2. In randomized blocks, inject one fault at a time: (a) controlled network contention or a documented fabric impairment, (b) a supported GPU throttle/health condition, and (c) a workload-only rank straggler. Include sham/no-fault blocks. Never use undocumented or destructive device changes.
3. Collect synchronized NCCL RAS/diagnostic output, DCGM GPU fields, NIC/RDMA and switch counters available in that fabric, job/rank/device/link topology, and workload step timing. Record counter resets, sampling intervals, missingness, and clock uncertainty.
4. Blind the diagnostic to fault labels. Compare its top-1/top-k attribution and abstention against the injected cause and existing-tool/operator workflow. Report precision/recall, false positive rate, calibration, time-to-correct-localization, and GPU-hours lost; include confidence intervals and repeated runs.
5. Apply only a pre-approved human intervention, then test sustained recovery in the same workload and infrastructure signals. Compare with standard operator practice.

**Primary falsifier:** with adequate coverage and blinded labels, the cross-layer join fails to improve correct localization/time-to-correct-action over existing tools, or its false-positive/abstention costs erase the benefit. A second falsifier is that fault labels are not separable from workload/topology covariates in repeated randomized runs.

The highest-information first experiment is the three-arm controlled comparison (network fault vs workload straggler vs sham) under the *same* collective workload. It directly tests whether the proposed cross-layer correlation distinguishes causes rather than merely detecting that the collective got slower. GPU health can follow after the network-vs-straggler result is measured.

## Limitations and safety

- No GPU/NCCL/CUDA hardware, driver, `nvidia-smi`, `nvcc`, or `nccl-tests` binary was available in this environment; no hardware experiment or performance benchmark was run.
- No live telemetry adapters, collector, persistence, dashboard, alert, scheduler integration, or automatic remediation are implemented.
- The diagnostic kernel does not use NIC throughput/bandwidth observations; although the event schema reserves NIC byte-rate metrics, it cannot yet identify a bandwidth collapse from traffic-rate evidence.
- The prototype has no production calibration, clock-skew model, counter-reset handling, tenant authorization, or scalable stream processing. It is not suitable for operational decisions.
- Research observations must not contain CivicAI documents, public-sector records, PII, credentials, or other application payloads. Keep identifiers pseudonymous and cluster data under the cluster owner's access/retention policy.
- Simulation results demonstrate only that the stated synthetic rules pass their own deterministic tests. They do not establish technical efficacy, market need, or measured GPU-hour savings.
