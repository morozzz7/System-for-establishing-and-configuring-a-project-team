package service

// This workflow service is the persistence-free vertical slice for phase 3.6.
// Production persistence can replace the maps without changing the HTTP or ML seams.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/teamopt/backend/internal/domain"
	"github.com/teamopt/backend/internal/explain"
	"github.com/teamopt/backend/internal/metrics"
	"github.com/teamopt/backend/internal/mlclient"
	"github.com/teamopt/backend/internal/platform/actor"
	"github.com/teamopt/backend/internal/repository"
	"github.com/teamopt/backend/internal/runinput"
	"github.com/teamopt/backend/internal/validator"
)

type BriefInput struct{ Title, SourceType, Language, Text, RequestedStartWeek, DeadlineWeek string }
type BriefRecord struct {
	BriefID, Title, SourceType, Language, Status string
	RequestedStartWeek, DeadlineWeek             string
	CreatedAt                                    time.Time
	Text                                         string
	Requirements                                 []map[string]any
	Review                                       []map[string]any
	Diagnostics                                  map[string]any
	ReasonCodes                                  []string
}

var ErrDecisionExists = errors.New("decision already recorded")
var ErrVariantNotFound = errors.New("variant not found")

type WorkflowService struct {
	mu         sync.RWMutex
	ml         *mlclient.Client
	briefs     map[string]*BriefRecord
	briefJobs  chan struct{}
	runs       map[string]map[string]any
	snapshots  map[string]*runinput.Snapshot
	variants   map[string]map[string]map[string]any // runID -> variantID -> full Variant payload
	details    map[string]map[string]explain.VariantDetail
	varresults map[string]map[string]metrics.VariantResult // runID -> variantID -> authoritative result
	decisions  map[string]map[string]any                   // runID -> decision record
	audits     map[string][]domain.AuditEntry              // entityID -> audit entries (fallback)
	candidates CandidateSource
	stores     *WorkflowStores
	decisionMu sync.Mutex
	next       int
}

func NewWorkflowService(ml *mlclient.Client) *WorkflowService {
	return &WorkflowService{
		ml:         ml,
		briefs:     map[string]*BriefRecord{},
		briefJobs:  make(chan struct{}, 4),
		runs:       map[string]map[string]any{},
		snapshots:  map[string]*runinput.Snapshot{},
		variants:   map[string]map[string]map[string]any{},
		details:    map[string]map[string]explain.VariantDetail{},
		varresults: map[string]map[string]metrics.VariantResult{},
		decisions:  map[string]map[string]any{},
		audits:     map[string][]domain.AuditEntry{},
	}
}

// SetCandidateSource wires the persistent employee pool into runs. The in-memory
// workflow slice keeps its deterministic stand-ins when no source is configured.
func (s *WorkflowService) SetCandidateSource(source CandidateSource) {
	s.candidates = source
}

func (s *WorkflowService) CreateBrief(ctx context.Context, input BriefInput) (*BriefRecord, error) {
	record := s.newBrief(input, "uploaded")
	if _, err := s.extractBrief(ctx, record, 20*time.Second, s.ml.ExtractWithOutcome); err != nil {
		return nil, err
	}
	if err := s.saveBrief(ctx, record); err != nil {
		return nil, err
	}
	return record, nil
}

func (s *WorkflowService) newBrief(input BriefInput, status string) *BriefRecord {
	s.mu.Lock()
	s.next++
	seq := s.next
	s.mu.Unlock()
	record := &BriefRecord{
		BriefID: s.newBriefID(seq), Title: input.Title, SourceType: input.SourceType, Language: input.Language,
		Status: status, RequestedStartWeek: input.RequestedStartWeek, DeadlineWeek: input.DeadlineWeek,
		CreatedAt: time.Now().UTC(), Text: input.Text,
	}
	if start, deadline, ok := briefTimeline(record); ok {
		record.RequestedStartWeek, record.DeadlineWeek = start, deadline
	}
	return record
}

func (s *WorkflowService) extractBrief(ctx context.Context, record *BriefRecord, timeout time.Duration,
	extract func(context.Context, any, any) (mlclient.Outcome, error),
) (mlclient.Outcome, error) {
	req := map[string]any{"request_id": "req_brief" + record.BriefID[4:], "brief_id": record.BriefID, "locale": record.Language,
		"brief":    map[string]any{"language": record.Language, "text": record.Text, "source_type": record.SourceType},
		"taxonomy": map[string]any{}, "options": map[string]any{"max_requirements": 60, "min_confidence": 0.55, "return_candidates": true, "timeout_ms": timeout.Milliseconds()}}
	var response struct {
		Requirements []map[string]any `json:"requirements"`
		Review       []map[string]any `json:"requirements_for_review"`
		Diagnostics  map[string]any   `json:"diagnostics"`
		Warnings     []string         `json:"warnings"`
	}
	outcome, err := extract(ctx, req, &response)
	if err != nil {
		slog.WarnContext(ctx, "brief extraction failed", "brief_id", record.BriefID, "kind", outcome.Kind,
			"attempts", outcome.Calls, "latency_ms", outcome.Latency.Milliseconds())
		return outcome, err
	}
	if response.Diagnostics == nil {
		response.Diagnostics = map[string]any{}
	}
	response.Diagnostics["ml_status"] = outcome.Status
	response.Diagnostics["ml_attempts"] = outcome.Calls
	record.Status = "extracted"
	if len(response.Review) > 0 {
		record.Status = "needs_review"
	}
	record.Requirements, record.Review, record.Diagnostics = response.Requirements, response.Review, response.Diagnostics
	return outcome, nil
}

func (s *WorkflowService) saveBrief(ctx context.Context, record *BriefRecord) error {
	if err := s.persistBrief(ctx, record); err != nil {
		return fmt.Errorf("persist brief: %w", err)
	}
	s.mu.Lock()
	s.briefs[record.BriefID] = record
	s.mu.Unlock()
	return nil
}

func (s *WorkflowService) ListBriefs() []*BriefRecord {
	s.mu.RLock()
	byID := make(map[string]*BriefRecord, len(s.briefs))
	for id, b := range s.briefs {
		byID[id] = b
	}
	repo := s.stores
	s.mu.RUnlock()

	if repo != nil && repo.Briefs != nil {
		rows, err := repo.Briefs.List(context.Background())
		if err != nil {
			slog.Warn("list briefs from store", "error", err)
		}
		for _, row := range rows {
			if _, exists := byID[row.BriefID]; exists {
				continue
			}
			byID[row.BriefID] = briefFromStored(row)
		}
	}

	out := make([]*BriefRecord, 0, len(byID))
	for _, b := range byID {
		out = append(out, briefWithCurrentStatus(b))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].BriefID < out[j].BriefID
	})
	return out
}

func (s *WorkflowService) GetBrief(id string) (*BriefRecord, bool) {
	s.mu.RLock()
	b, ok := s.briefs[id]
	repo := s.stores
	s.mu.RUnlock()
	if ok {
		return briefWithCurrentStatus(b), true
	}
	if repo == nil || repo.Briefs == nil {
		return nil, false
	}
	row, err := repo.Briefs.Get(context.Background(), id)
	if err != nil {
		return nil, false
	}
	return briefWithCurrentStatus(briefFromStored(row)), true
}

func (s *WorkflowService) ConfirmBrief(id string) (*BriefRecord, bool) {
	b, ok := s.GetBrief(id)
	if !ok {
		return nil, false
	}
	if !b.requirementsReady() {
		return b, false
	}
	s.mu.Lock()
	confirmed := *b
	confirmed.Status = "confirmed"
	confirmed.Requirements = append(append([]map[string]any(nil), b.Requirements...), b.Review...)
	confirmed.Review = nil
	s.briefs[id] = &confirmed
	s.mu.Unlock()
	s.confirmBriefStored(context.Background(), id)
	return &confirmed, true
}

// weightsPresets are the composite-score presets of contracts/reference.yaml
// (docs/METRICS.md "Starting weight presets"). They sum to 1.0.
var weightsPresets = map[string]map[string]float64{
	"fast": {
		"M1": 0.15, "M2": 0.15, "M3": 0.08, "M4": 0.07, "M5": 0.28, "M6": 0.04,
		"M7": 0.05, "M8": 0.06, "M9": 0.03, "M10": 0.03, "M11": 0.02, "M12": 0.04,
	},
	"economical": {
		"M1": 0.15, "M2": 0.12, "M3": 0.10, "M4": 0.05, "M5": 0.08, "M6": 0.27,
		"M7": 0.06, "M8": 0.06, "M9": 0.03, "M10": 0.04, "M11": 0.03, "M12": 0.01,
	},
	"balanced": {
		"M1": 0.15, "M2": 0.13, "M3": 0.10, "M4": 0.08, "M5": 0.15, "M6": 0.10,
		"M7": 0.08, "M8": 0.08, "M9": 0.05, "M10": 0.04, "M11": 0.02, "M12": 0.02,
	},
	"low_risk": {
		"M1": 0.12, "M2": 0.10, "M3": 0.08, "M4": 0.07, "M5": 0.10, "M6": 0.05,
		"M7": 0.12, "M8": 0.10, "M9": 0.10, "M10": 0.04, "M11": 0.02, "M12": 0.10,
	},
}

// CreateRun is the run pipeline of AGENTS.md:
// brief -> immutable snapshot -> ML optimize -> independent validator -> authoritative
// metrics -> contract-shaped TeamRun.
//
// The response never contains the solver's advisory metric estimates: every metric value,
// duration, cost and deficit in the payload is recomputed by Go from the stored snapshot
// and the variant's weekly assignments.
func (s *WorkflowService) CreateRun(ctx context.Context, briefID string, input map[string]any) (map[string]any, error) {
	b, ok := s.GetBrief(briefID)
	if !ok {
		return nil, fmt.Errorf("%w: brief %s not found", ErrInvalidRunInput, briefID)
	}
	if !b.requirementsReady() {
		return nil, fmt.Errorf("%w: brief %s has no extraction result", ErrInvalidRunInput, briefID)
	}
	if b.Status != "confirmed" && len(b.Review) > 0 {
		return nil, fmt.Errorf("%w: brief %s requires review", ErrInvalidRunInput, briefID)
	}
	if err := s.persistBrief(ctx, b); err != nil {
		return nil, fmt.Errorf("persist brief: %w", err)
	}

	s.mu.Lock()
	s.next++
	seq := s.next
	s.mu.Unlock()
	runID := s.newRunID(seq)
	createdAt := time.Now().UTC()

	data, err := s.runData(ctx, b, runID, input, createdAt)
	if err != nil {
		return nil, err
	}
	payload, err := s.computeAndStore(ctx, b.BriefID, runID, "", data, createdAt)
	if err != nil {
		return nil, err
	}
	return payload, nil
}

// computeAndStore runs the shared pipeline of AGENTS.md:
// immutable snapshot -> ML optimize -> independent validator -> authoritative metrics ->
// contract-shaped TeamRun, and stores the run, its snapshot, full variant payloads and
// explainer details. Both create and recalculation reuse it (ADR-007 §3). When parentRunID
// is non-empty the payload is marked as a recalculation run (contracts TeamRun.parent_run_id).
func (s *WorkflowService) computeAndStore(ctx context.Context, briefID, runID, parentRunID string, data runinput.Data, createdAt time.Time) (map[string]any, error) {
	if _, err := s.auditEvent(ctx, "run_started", "run", runID,
		fmt.Sprintf("Started run %s from brief %s", runID, briefID),
		map[string]any{"parent_run_id": parentRunID}); err != nil {
		return nil, err
	}
	snapshot, err := runinput.Build(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidRunInput, err.Error())
	}

	optRequest, err := buildOptimizeRequest(snapshot, fmt.Sprintf("req_run%s", runID[len("run_"):]))
	if err != nil {
		return nil, err
	}
	var optResponse optimizeResponse
	optOutcome, err := s.ml.OptimizeWithOutcome(ctx, optRequest, &optResponse,
		mlclient.WithOptimizeTimeLimitMS(data.TimeLimitMS))
	if err != nil {
		slog.WarnContext(ctx, "optimization failed", "kind", optOutcome.Kind,
			"attempts", optOutcome.Calls, "latency_ms", optOutcome.Latency.Milliseconds())
		return nil, err
	}

	// "Solver proposes, Go verifies": the validator is the rejecting seam, the metrics
	// package is the only source of numbers. Variants rejected here never reach the user.
	proposals := proposalsFromResponse(optResponse, snapshot)
	validatorInput := buildValidatorInput(snapshot)
	v := validator.New()
	accepted := make([]metrics.Proposal, 0, len(proposals))
	validatorRejected := 0
	for _, proposal := range proposals {
		validatorInput.Variant = variantForValidator(proposal, runID, optResponse)
		result, err := v.Validate(validatorInput)
		if err != nil {
			return nil, fmt.Errorf("validate variant %s: %w", proposal.VariantID, err)
		}
		if !result.GatePass {
			validatorRejected++
			slog.WarnContext(ctx, "validator rejected proposed variant",
				"run_id", runID,
				"variant_id", proposal.VariantID,
				"violations", result.Violations,
				"reason_codes", result.ReasonCodes,
				"details", result.Details,
			)
			continue
		}
		accepted = append(accepted, proposal)
	}

	computed, rejectedByGate, err := computeServed(snapshot, accepted)
	if err != nil {
		return nil, err
	}
	validatorRejected += rejectedByGate

	payloads, details := buildVariantViews(snapshot, accepted, computed, optResponse, runID, scheduleConfig(snapshot))
	payload := runPayload(runID, briefID, data, computed.Variants, computed.Set, optResponse, validatorRejected, createdAt, optOutcome)
	if parentRunID != "" {
		payload["parent_run_id"] = parentRunID
	}

	varResults := make(map[string]metrics.VariantResult, len(computed.Variants))
	for _, vr := range computed.Variants {
		varResults[vr.VariantID] = vr
	}

	// Publish to memory only after the durable write commits; otherwise a failed
	// transaction could leave this process serving a run that was rolled back.
	if err := s.persistComputed(ctx, briefID, runID, parentRunID, payload, data, snapshot, payloads, details, varResults, createdAt); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.runs[runID] = payload
	s.snapshots[runID] = snapshot
	s.variants[runID] = payloads
	s.details[runID] = details
	s.varresults[runID] = varResults
	s.mu.Unlock()
	if _, err := s.auditEvent(ctx, "run_finished", "run", runID,
		fmt.Sprintf("Finished run %s with status %v", runID, payload["status"]),
		map[string]any{"status": payload["status"], "variant_count": len(varResults)}); err != nil {
		return nil, err
	}
	return payload, nil
}

func scheduleConfig(snapshot *runinput.Snapshot) metrics.ScheduleConfig {
	return metrics.ScheduleConfig{
		MonteCarloRuns:          metrics.DefaultMonteCarloRuns,
		Seed:                    snapshot.Seed(),
		PortfolioTauWorkingDays: metrics.DefaultPortfolioTauWorkingDays,
	}
}

// computeServed computes the authoritative metrics of the validator-accepted variants and
// removes the ones Go still refuses to serve: a variant that fails the recomputed G1-G5
// gate or has no computable duration is not shown to the user (AGENTS.md hard rule 6).
//
// Dropping a variant changes the run-relative references (M5's T_best, M6's C_min/C_ref),
// so the run is recomputed once without it. The second pass is a defense in depth: it only
// happens when the validator and the metrics gate disagree, which is a defect signal.
func computeServed(snapshot *runinput.Snapshot, accepted []metrics.Proposal) (metrics.RunResult, int, error) {
	proposals := accepted
	rejected := 0
	for attempt := 0; ; attempt++ {
		computed, err := metrics.ComputeRun(metrics.RunInput{
			Snapshot:  snapshot,
			Proposals: proposals,
			Schedule:  scheduleConfig(snapshot),
		})
		if err != nil {
			return metrics.RunResult{}, rejected, fmt.Errorf("compute metrics: %w", err)
		}
		servable := make(map[string]bool, len(computed.Variants))
		for _, variant := range computed.Variants {
			if variant.GatePass && variant.ScheduleError == "" {
				servable[variant.VariantID] = true
			}
		}
		kept := make([]metrics.Proposal, 0, len(proposals))
		for _, proposal := range proposals {
			if servable[proposal.VariantID] {
				kept = append(kept, proposal)
			}
		}
		if len(kept) == len(proposals) || attempt > 0 {
			return computed, rejected, nil
		}
		rejected += len(proposals) - len(kept)
		proposals = kept
	}
}

// GetSnapshot returns the immutable snapshot a run was computed from (for audit and
// recalculation with a constraint override).
func (s *WorkflowService) GetSnapshot(runID string) (*runinput.Snapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snapshot, ok := s.snapshots[runID]
	return snapshot, ok
}

func (s *WorkflowService) GetRun(id string) (map[string]any, bool) {
	s.mu.RLock()
	repo := s.stores
	s.mu.RUnlock()
	if repo != nil && repo.Runs != nil {
		if run, err := repo.Runs.Get(context.Background(), id); err == nil {
			return storedRun(run), true
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.runs[id]
	return r, ok
}

// runData builds the run snapshot input from the confirmed brief and the request body.
// When a CandidateSource is configured the pool comes from the employee, competency,
// assignment and capacity tables; the deterministic stand-ins remain the fallback for the
// in-memory vertical slice used by unit tests.
func (s *WorkflowService) runData(ctx context.Context, b *BriefRecord, runID string, input map[string]any, createdAt time.Time) (runinput.Data, error) {
	weeks, err := horizonWeeks(input, b)
	if err != nil {
		return runinput.Data{}, err
	}
	// A missing calendar is a G5 data-integrity failure, never an implicit five-day week.
	if err := domain.ValidateCalendarYears(weeks); err != nil {
		return runinput.Data{}, fmt.Errorf("%w: %s", ErrInvalidRunInput, err.Error())
	}
	preset, err := runPreset(input)
	if err != nil {
		return runinput.Data{}, err
	}
	weights, err := runWeights(input, preset)
	if err != nil {
		return runinput.Data{}, err
	}
	constraints, err := runConstraints(input)
	if err != nil {
		return runinput.Data{}, err
	}
	requirements, err := requirementsFromBrief(b.Requirements)
	if err != nil {
		return runinput.Data{}, err
	}
	portfolio := []runinput.PortfolioProject{}
	if len(weeks) > 0 {
		portfolio, err = s.portfolioForRun(ctx, weeks[0], weeks[len(weeks)-1])
		if err != nil {
			return runinput.Data{}, fmt.Errorf("load portfolio: %w", err)
		}
	}

	candidates := demoCandidates(requirements, weeks)
	if s.candidates != nil {
		candidates, err = s.candidates.Candidates(ctx, requirements, weeks, candidateFilterFromInput(input))
		if err != nil {
			return runinput.Data{}, err
		}
		if len(candidates) == 0 {
			return runinput.Data{}, fmt.Errorf("%w: no active employees match the brief requirements", ErrInvalidRunInput)
		}
	}

	return runinput.Data{
		RunID:        runID,
		BriefID:      b.BriefID,
		Preset:       preset,
		K:            runK(input),
		Seed:         clampSeed(int64Option(input, "seed", 42)),
		TimeLimitMS:  runTimeLimit(input),
		Horizon:      weeks,
		Weights:      weights,
		Requirements: requirements,
		Candidates:   candidates,
		Constraints:  constraints,
		Portfolio:    portfolio,
		CreatedAt:    createdAt,
	}, nil
}

// demoGrades and demoCostCoefficients keep the demo candidates anonymous: cost is a
// coefficient by grade, never a personal rate.
const (
	demoGrade           = "M"
	demoCostCoefficient = 1.4
	demoWeeklyNormHours = 40.0
)

// demoCandidates derives one synthetic, fully available candidate per requirement.
func demoCandidates(requirements []runinput.Requirement, weeks []string) []runinput.Candidate {
	out := make([]runinput.Candidate, 0, len(requirements))
	for i, requirement := range requirements {
		levels := map[string]int{}
		if requirement.CompetencyID != nil {
			levels[*requirement.CompetencyID] = 5
		}
		capacity := make([]runinput.CapacityRow, 0, len(weeks))
		for _, week := range weeks {
			capacity = append(capacity, runinput.CapacityRow{
				Week: week, WorkingDays: 5, NormHours: demoWeeklyNormHours,
				AssignedHours: 0, AbsentHours: 0, FreeHours: demoWeeklyNormHours,
			})
		}
		out = append(out, runinput.Candidate{
			EmployeeID:        fmt.Sprintf("emp_demo%04d", i+1),
			Grade:             demoGrade,
			CostCoefficient:   demoCostCoefficient,
			RoleProfileID:     requirement.RoleID,
			EmploymentType:    "internal",
			BenchFlag:         true,
			ExperienceScore:   nil,
			CurrentProjectIDs: []string{},
			CompetencyLevels:  levels,
			Capacity:          capacity,
		})
	}
	return out
}

// requirementsFromBrief normalizes the extracted requirement maps into snapshot
// requirements. Anything that cannot be mapped is reported, never guessed.
func requirementsFromBrief(items []map[string]any) ([]runinput.Requirement, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: the brief has no requirements to plan", ErrInvalidRunInput)
	}
	out := make([]runinput.Requirement, 0, len(items))
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		reqID, _ := item["requirement_id"].(string)
		if reqID == "" {
			return nil, fmt.Errorf("%w: requirements[%d] has no requirement_id", ErrInvalidRunInput, i)
		}
		if seen[reqID] {
			return nil, fmt.Errorf("%w: requirement_id %s is duplicated", ErrInvalidRunInput, reqID)
		}
		seen[reqID] = true
		role, _ := item["role"].(map[string]any)
		roleID, _ := role["role_id"].(string)
		if roleID == "" {
			return nil, fmt.Errorf("%w: requirement %s has no role_id", ErrInvalidRunInput, reqID)
		}
		var competency *string
		competencyName := ""
		if comp, ok := item["competency"].(map[string]any); ok {
			competencyName, _ = comp["name_ru"].(string)
			if id, _ := comp["competency_id"].(string); id != "" {
				value := id
				competency = &value
			}
		}
		roleName, _ := role["name_ru"].(string)
		level := intOption(item, "level", 0)
		if level < 1 || level > 5 {
			return nil, fmt.Errorf("%w: requirement %s has level %d outside 1..5", ErrInvalidRunInput, reqID, level)
		}
		criticality, _ := item["criticality"].(string)
		if _, ok := runinput.CriticalityWeights[criticality]; !ok {
			return nil, fmt.Errorf("%w: requirement %s has criticality %q", ErrInvalidRunInput, reqID, criticality)
		}
		headcount := intOption(item, "headcount", 0)
		if headcount < 1 {
			headcount = 1
		}
		effort, err := effortFromBrief(item["effort"])
		if err != nil {
			return nil, fmt.Errorf("requirement %s: %w", reqID, err)
		}
		allowsExternal := true
		if value, ok := item["allows_external"].(bool); ok {
			allowsExternal = value
		}
		out = append(out, runinput.Requirement{
			RequirementID:    reqID,
			RoleID:           roleID,
			CompetencyID:     competency,
			Level:            level,
			Criticality:      criticality,
			Headcount:        headcount,
			Effort:           effort,
			AllowsExternal:   allowsExternal,
			RoleNameRU:       roleName,
			CompetencyNameRU: competencyName,
		})
	}
	return out, nil
}

// effortFromBrief reads the three-point estimate. A single number is never accepted
// (AGENTS.md hard rule 5).
func effortFromBrief(raw any) (runinput.Effort, error) {
	effort, ok := raw.(map[string]any)
	if !ok {
		return runinput.Effort{}, fmt.Errorf("%w: effort is missing", ErrInvalidRunInput)
	}
	min := floatOption(effort, "min_person_days", 0)
	likely := floatOption(effort, "likely_person_days", 0)
	max := floatOption(effort, "max_person_days", 0)
	if min <= 0 || likely <= 0 || max <= 0 {
		return runinput.Effort{}, fmt.Errorf("%w: effort must be positive in all three points", ErrInvalidRunInput)
	}
	if min > likely || likely > max {
		return runinput.Effort{}, fmt.Errorf("%w: effort must satisfy min <= likely <= max", ErrInvalidRunInput)
	}
	return runinput.Effort{MinPersonDays: min, LikelyPersonDays: likely, MaxPersonDays: max}, nil
}

// isoWeekInText finds ISO week mentions in brief text. Planning weeks are cited explicitly
// in technical briefs; taking the first and last is deterministic and needs no LLM.
var isoWeekInText = regexp.MustCompile(`\b20\d{2}-W\d{2}\b`)

// briefTimeline returns the planning window recorded on a brief: explicit upload fields first,
// then the first and last ISO week mentioned in the brief text.
func briefTimeline(b *BriefRecord) (string, string, bool) {
	start, deadline := b.RequestedStartWeek, b.DeadlineWeek
	if !domain.ValidateWeekKey(start) {
		start = ""
	}
	if !domain.ValidateWeekKey(deadline) {
		deadline = ""
	}
	mentioned := make([]string, 0, 2)
	for _, week := range isoWeekInText.FindAllString(b.Text, -1) {
		if domain.ValidateWeekKey(week) {
			mentioned = append(mentioned, week)
		}
	}
	if start == "" && len(mentioned) > 0 {
		start = mentioned[0]
	}
	if deadline == "" && len(mentioned) > 0 {
		deadline = mentioned[len(mentioned)-1]
	}
	if start == "" || deadline == "" {
		return "", "", false
	}
	if start > deadline {
		start, deadline = deadline, start
	}
	return start, deadline, true
}

// addWeeks returns the ISO week key n weeks after start (n may be negative).
func addWeeks(start string, n int) string {
	year, week, err := domain.ParseWeek(start)
	if err != nil {
		return start
	}
	monday := domain.WeekMonday(year, week).AddDate(0, 0, n*7)
	endYear, endWeek := monday.ISOWeek()
	return domain.FormatWeek(endYear, endWeek)
}

// horizonWeeks reads the requested horizon. When the request omits it, the window comes from
// the brief; the three-week default applies only when neither source provides one. Weeks are
// sorted chronologically because ISO week keys sort lexicographically.
func horizonWeeks(input map[string]any, b *BriefRecord) ([]string, error) {
	raw, ok := input["horizon"].(map[string]any)
	if !ok {
		start, deadline, hasWindow := briefTimeline(b)
		if !hasWindow {
			return []string{"2026-W10", "2026-W11", "2026-W12"}, nil
		}
		if start == deadline {
			deadline = addWeeks(start, 11)
		}
		weeks, err := domain.WeekRange(start, deadline)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid brief horizon %s..%s: %v", ErrInvalidRunInput, start, deadline, err)
		}
		return weeks, nil
	}
	startWeek, _ := raw["start_week"].(string)
	endWeek, _ := raw["end_week"].(string)
	if startWeek != "" || endWeek != "" {
		briefStart, briefEnd, _ := briefTimeline(b)
		if startWeek == "" {
			if briefStart != "" && (endWeek == "" || briefStart <= endWeek) {
				startWeek = briefStart
			} else if endWeek != "" {
				startWeek = addWeeks(endWeek, -11)
			}
		}
		if endWeek == "" {
			if briefEnd != "" && briefEnd >= startWeek {
				endWeek = briefEnd
			} else if startWeek != "" {
				endWeek = addWeeks(startWeek, 11)
			}
		}
		weeks, err := domain.WeekRange(startWeek, endWeek)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid horizon range %s..%s: %v", ErrInvalidRunInput, startWeek, endWeek, err)
		}
		if len(weeks) == 0 {
			return nil, fmt.Errorf("%w: horizon.weeks must not be empty", ErrInvalidRunInput)
		}
		return weeks, nil
	}

	list, _ := raw["weeks"].([]any)
	weeks := make([]string, 0, len(list))
	for i, entry := range list {
		week, _ := entry.(string)
		if !domain.ValidateWeekKey(week) {
			return nil, fmt.Errorf("%w: horizon.weeks[%d] = %q is not an ISO week key", ErrInvalidRunInput, i, week)
		}
		weeks = append(weeks, week)
	}
	if len(weeks) == 0 {
		return nil, fmt.Errorf("%w: horizon.weeks must not be empty", ErrInvalidRunInput)
	}
	sort.Strings(weeks)
	for i := 1; i < len(weeks); i++ {
		if weeks[i] == weeks[i-1] {
			return nil, fmt.Errorf("%w: horizon.weeks contains %s twice", ErrInvalidRunInput, weeks[i])
		}
	}
	return weeks, nil
}

func runPreset(input map[string]any) (string, error) {
	preset, _ := input["preset"].(string)
	if preset == "" {
		return "balanced", nil
	}
	if !runinput.Presets[preset] {
		return "", fmt.Errorf("%w: preset %q must be one of fast, economical, balanced, low_risk", ErrInvalidRunInput, preset)
	}
	return preset, nil
}

// requiredWeightKeys are the components the solver objective requires (contracts
// ml-openapi.yaml OptimizeWeights.required).
var requiredWeightKeys = []string{"M1", "M2", "M3", "M5", "M6", "M7", "M8", "M9", "M10", "M11"}

// runWeights returns the objective weights: the preset unless the request overrides them.
// Either way the weights are normalized to sum 1.0, because both the solver contract and
// the composite score treat them as a distribution.
func runWeights(input map[string]any, preset string) (map[string]float64, error) {
	weights := make(map[string]float64, len(weightsPresets[preset]))
	for key, value := range weightsPresets[preset] {
		weights[key] = value
	}
	if raw, ok := input["weights"].(map[string]any); ok && len(raw) > 0 {
		weights = make(map[string]float64, len(raw))
		for key, value := range raw {
			weight, ok := value.(float64)
			if !ok {
				return nil, fmt.Errorf("%w: weights[%s] must be a number", ErrInvalidRunInput, key)
			}
			if weight < 0 || weight > 1 {
				return nil, fmt.Errorf("%w: weights[%s] = %v must be in [0,1]", ErrInvalidRunInput, key, weight)
			}
			if weight == 0 {
				continue
			}
			weights[key] = weight
		}
	}
	sum := 0.0
	for _, weight := range weights {
		sum += weight
	}
	if sum <= 0 {
		return nil, fmt.Errorf("%w: weights must sum to a positive value", ErrInvalidRunInput)
	}
	for _, key := range requiredWeightKeys {
		if weights[key] <= 0 {
			return nil, fmt.Errorf("%w: weights[%s] must be positive for the solver objective", ErrInvalidRunInput, key)
		}
	}
	for key, weight := range weights {
		weights[key] = weight / sum
	}
	return weights, nil
}

func runConstraints(input map[string]any) (runinput.Constraints, error) {
	constraints := runinput.Constraints{MaxUtilizationRatio: 0.95}
	raw, ok := input["constraints"].(map[string]any)
	if !ok {
		return constraints, nil
	}
	var err error
	constraints.ForceInclude, err = idList(raw, "force_include")
	if err != nil {
		return runinput.Constraints{}, err
	}
	constraints.ForceExclude, err = idList(raw, "force_exclude")
	if err != nil {
		return runinput.Constraints{}, err
	}
	constraints.FreezeMembers, err = idList(raw, "freeze_members")
	if err != nil {
		return runinput.Constraints{}, err
	}
	constraints.MaxTeamSize = intOption(raw, "max_team_size", constraints.MaxTeamSize)
	constraints.MinTeamSize = intOption(raw, "min_team_size", constraints.MinTeamSize)
	constraints.MinBusFactor = intOption(raw, "min_bus_factor", constraints.MinBusFactor)
	constraints.BudgetCapUnits = floatOption(raw, "budget_cap_units", constraints.BudgetCapUnits)
	constraints.MaxUtilizationRatio = floatOption(raw, "max_utilization_ratio", constraints.MaxUtilizationRatio)
	if deadline, ok := raw["deadline_week"].(string); ok && deadline != "" {
		if !domain.ValidateWeekKey(deadline) {
			return runinput.Constraints{}, fmt.Errorf("%w: deadline_week %q is not an ISO week key", ErrInvalidRunInput, deadline)
		}
		constraints.DeadlineWeek = deadline
	}
	if forbid, ok := raw["forbid_external"].(bool); ok {
		constraints.ForbidExternal = forbid
	}
	return constraints, nil
}

func idList(raw map[string]any, key string) ([]string, error) {
	value, ok := raw[key]
	if !ok || value == nil {
		return []string{}, nil
	}
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: constraints.%s must be an array", ErrInvalidRunInput, key)
	}
	out := make([]string, 0, len(list))
	for i, entry := range list {
		id, ok := entry.(string)
		if !ok || !domain.EmployeeIDRe.MatchString(id) {
			return nil, fmt.Errorf("%w: constraints.%s[%d] is not an employee id", ErrInvalidRunInput, key, i)
		}
		out = append(out, id)
	}
	return out, nil
}

func runK(input map[string]any) int {
	k := intOption(input, "k", 2)
	if k < 2 {
		return 2 // contracts OptimizeRequest.k: the solver returns 2..3 variants
	}
	if k > 3 {
		return 3
	}
	return k
}

func runTimeLimit(input map[string]any) int {
	limit := intOption(input, "time_limit_ms", 10000)
	if limit < 1000 {
		return 1000
	}
	if limit > 60000 {
		return 60000
	}
	return limit
}

func intOption(raw map[string]any, key string, fallback int) int {
	switch value := raw[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	case int64:
		return int(value)
	}
	return fallback
}

func floatOption(raw map[string]any, key string, fallback float64) float64 {
	switch value := raw[key].(type) {
	case float64:
		return value
	case int:
		return float64(value)
	}
	return fallback
}

func clampSeed(seed int64) int64 {
	if seed > 2147483647 {
		return 2147483647
	}
	if seed < 0 {
		return 0
	}
	return seed
}

func int64Option(raw map[string]any, key string, fallback int64) int64 {
	switch value := raw[key].(type) {
	case float64:
		return int64(value)
	case int:
		return int64(value)
	case int64:
		return value
	}
	return fallback
}

// runPayload shapes the authoritative result as contracts TeamRun. Every number comes from
// internal/metrics; the solver's advisory metrics are not part of the payload.
func solveTimeMS(resp optimizeResponse, outcome mlclient.Outcome) int {
	if resp.Solver.WallTimeMS > 0 {
		return resp.Solver.WallTimeMS
	}
	return int(outcome.Latency.Milliseconds())
}

func runPayload(
	runID, briefID string,
	data runinput.Data,
	variants []metrics.VariantResult,
	set metrics.VariantSetDiagnostics,
	resp optimizeResponse,
	validatorRejected int,
	createdAt time.Time,
	outcome mlclient.Outcome,
) map[string]any {
	horizon := data.Horizon
	variantPayload := make([]any, 0, len(variants))
	status := "succeeded"
	if len(variants) == 0 {
		status = "failed"
	}
	for _, variant := range variants {
		if variant.DeficitCount > 0 {
			status = "partial"
		}
		variantPayload = append(variantPayload, map[string]any{
			"variant_id":     variant.VariantID,
			"label":          variant.Label,
			"gate_pass":      variant.GatePass,
			"gate":           variant.Gate,
			"score":          variant.Metrics.Score,
			"team_size":      variant.TeamSize,
			"duration":       variant.Duration,
			"cost_units":     variant.CostUnits,
			"metric_values":  variant.Metrics,
			"metric_details": variant.Details,
			"deficit_count":  variant.DeficitCount,
			"reason_codes":   []string{},
		})
	}
	if validatorRejected > 0 && status == "succeeded" {
		status = "partial"
	}
	return map[string]any{
		"run_id":        runID,
		"brief_id":      briefID,
		"status":        status,
		"preset":        data.Preset,
		"k":             data.K,
		"seed":          data.Seed,
		"time_limit_ms": data.TimeLimitMS,
		"horizon": map[string]any{
			"start_week": horizon[0],
			"end_week":   horizon[len(horizon)-1],
			"weeks":      horizon,
		},
		"created_at":  createdAt,
		"finished_at": time.Now().UTC(),
		"diagnostics": map[string]any{
			"solver_status":      resp.solverStatus(),
			"solve_time_ms":      solveTimeMS(resp, outcome),
			"ml_status":          outcome.Status,
			"ml_attempts":        outcome.Calls,
			"validator_rejected": validatorRejected,
			"fallback_used":      false,
			"metrics_version":    metrics.Version,
			"contract_version":   "v1",
		},
		"variants":     variantPayload,
		"variant_set":  set,
		"reason_codes": append([]string{}, resp.ReasonCodes...),
	}
}

type DecisionInput struct {
	VariantID    string           `json:"variant_id"`
	DecidedBy    string           `json:"decided_by"`
	Comment      string           `json:"comment,omitempty"`
	EditsApplied []map[string]any `json:"edits_applied,omitempty"`
}

type DecisionResponse struct {
	RunID        string    `json:"run_id"`
	VariantID    string    `json:"variant_id"`
	DecidedAt    time.Time `json:"decided_at"`
	DecidedBy    string    `json:"decided_by"`
	EditsCount   int       `json:"edits_count"`
	AuditEventID string    `json:"audit_event_id"`
}

func (s *WorkflowService) RecordDecision(ctx context.Context, runID string, input DecisionInput) (*DecisionResponse, error) {
	s.decisionMu.Lock()
	defer s.decisionMu.Unlock()

	run, ok := s.GetRun(runID)
	if !ok {
		return nil, ErrRunNotFound
	}
	if input.VariantID == "" {
		return nil, fmt.Errorf("%w: variant_id is required", ErrInvalidRunInput)
	}
	found := false
	for _, raw := range wfSlice(run["variants"]) {
		if wfString(wfMap(raw)["variant_id"]) == input.VariantID {
			found = true
			break
		}
	}
	if !found {
		if variant, ok := s.GetVariant(runID, input.VariantID); ok && variant != nil {
			found = true
		}
	}
	if !found {
		return nil, ErrVariantNotFound
	}

	decidedBy := actor.FromContext(ctx)
	auditID := s.newAuditID()
	now := time.Now().UTC()

	s.mu.RLock()
	repo := s.stores
	_, inMemoryExists := s.decisions[runID]
	s.mu.RUnlock()
	summary := truncateRunes(fmt.Sprintf("Variant %s chosen by %s with %d manual edits.",
		input.VariantID, decidedBy, len(input.EditsApplied)), 500)
	var auditEntry domain.AuditEntry
	if repo != nil && repo.Decisions != nil {
		decision := domain.Decision{
			RunID: runID, VariantID: input.VariantID, DecidedAt: now,
			DecidedBy: decidedBy, Comment: input.Comment,
			EditsApplied: wfJSON(input.EditsApplied), AuditEventID: auditID,
		}
		auditEntry = domain.AuditEntry{
			EventID: auditID, At: now, Actor: decidedBy, Action: "decision_recorded",
			EntityType: "run", EntityID: runID, RequestID: domain.GenerateID("req_", 8),
			Summary: summary, Details: wfJSON(map[string]any{
				"variant_id": input.VariantID, "edits_count": len(input.EditsApplied),
			}),
		}
		if err := repo.Decisions.CreateWithAudit(ctx, decision, auditEntry); err != nil {
			if errors.Is(err, repository.ErrDecisionExists) {
				return nil, ErrDecisionExists
			}
			return nil, fmt.Errorf("persist decision: %w", err)
		}
	} else if inMemoryExists {
		return nil, ErrDecisionExists
	} else if _, err := s.auditEventWithID(ctx, auditID, "decision_recorded", "run", runID, summary,
		map[string]any{"variant_id": input.VariantID, "edits_count": len(input.EditsApplied)}); err != nil {
		return nil, err
	}

	resp := &DecisionResponse{
		RunID: runID, VariantID: input.VariantID, DecidedAt: now,
		DecidedBy: decidedBy, EditsCount: len(input.EditsApplied), AuditEventID: auditID,
	}
	s.mu.Lock()
	if repo != nil && repo.Decisions != nil {
		s.audits[runID] = append(s.audits[runID], auditEntry)
	}
	s.decisions[runID] = map[string]any{
		"run_id": runID, "variant_id": input.VariantID, "decided_at": now,
		"decided_by": decidedBy, "edits_count": len(input.EditsApplied),
		"audit_event_id": auditID, "comment": input.Comment,
	}
	s.mu.Unlock()
	return resp, nil
}

func (s *WorkflowService) GetDecision(runID string) (map[string]any, bool) {
	if d, ok := s.storedDecision(context.Background(), runID); ok {
		return d, true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.decisions[runID]
	return d, ok
}
