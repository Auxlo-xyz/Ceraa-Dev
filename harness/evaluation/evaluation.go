package evaluation

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"ceraa/harness/flock"
	"ceraa/internal/atomicfile"
	"ceraa/internal/sessiondb"
)

const schemaVersion = 1

var (
	ErrQualityBelowBaseline      = errors.New("candidate quality is below baseline")
	ErrCostPerTaskAboveThreshold = errors.New("candidate cost per task is above threshold")
	ErrCostUnknown               = errors.New("candidate cost is unknown for one or more tasks")
	ErrBaselineNotFound          = errors.New("baseline not found")
)

type RunMetrics struct {
	ID         string    `json:"id,omitempty"`
	Success    bool      `json:"success"`
	Tokens     int       `json:"tokens"`
	Requests   int       `json:"requests"`
	Cost       float64   `json:"cost"`
	CostKnown  bool      `json:"cost_known"`
	RecordedAt time.Time `json:"recorded_at,omitempty"`

	// Verifier: a post-run correctness check (build, test suite, spot
	// question) recorded with its result. VerifierKnown says one ran; a run
	// with no verifier is not silently counted as a pass.
	VerifierPass  bool `json:"verifier_pass,omitempty"`
	VerifierKnown bool `json:"verifier_known,omitempty"`
	// Consistency is the fraction of repeated attempts that agree on the
	// outcome, when the caller measures it; 0 and absent mean unmeasured.
	Consistency float64 `json:"consistency,omitempty"`
	// Thrash and stall behaviour: how often the harness breakers fired and
	// how many provider-silence stalls the run hit. The trip rate, not the
	// success flag, is what distinguishes a run that got lucky from one
	// that worked.
	ThrashTrips int `json:"thrash_trips,omitempty"`
	Stalls      int `json:"stalls,omitempty"`
	// Compactions counts how many times the context was folded mid-run, the
	// input to compaction-fidelity work.
	Compactions int `json:"compactions,omitempty"`
	// Ground-truth recall: when a run carries a recall probe with known
	// answers, the fraction recalled. RecallKnown says a probe ran.
	RecallKnown bool    `json:"recall_known,omitempty"`
	RecallScore float64 `json:"recall_score,omitempty"`
	// Untrusted records that the provider's token counts failed
	// reconciliation, so the run's tokens and cache figures are fiction.
	Untrusted bool `json:"untrusted_telemetry,omitempty"`
	// Wall clock and step horizon: how long the run held the session and
	// how many turns it took, the decay curve nobody tracked before.
	WallClockMS int64 `json:"wall_clock_ms,omitempty"`
	Steps       int   `json:"steps,omitempty"`
}

type Summary struct {
	TotalRuns     int     `json:"total_runs"`
	Successes     int     `json:"successes"`
	Tokens        int     `json:"tokens"`
	Requests      int     `json:"requests"`
	Cost          float64 `json:"cost"`
	KnownCostRuns int     `json:"known_cost_runs"`
	Quality       float64 `json:"quality"`
	SuccessRate   float64 `json:"success_rate"`
	CostPerTask   float64 `json:"cost_per_task"`

	// Verified quality: pass rate over the runs a verifier actually ran.
	VerifierPasses     int     `json:"verifier_passes,omitempty"`
	VerifierKnownRuns  int     `json:"verifier_known_runs,omitempty"`
	VerifierRate       float64 `json:"verifier_rate,omitempty"`
	// Consistency: mean agreement across the runs that measured it.
	ConsistencySum     float64 `json:"-"`
	ConsistencyRuns    int     `json:"consistency_runs,omitempty"`
	Consistency        float64 `json:"consistency,omitempty"`
	// Thrash and stall trip rate: trips per run, the harness-effort signal.
	ThrashTrips        int     `json:"thrash_trips,omitempty"`
	Stalls             int     `json:"stalls,omitempty"`
	ThrashRate         float64 `json:"thrash_rate,omitempty"`
	// Compactions: how often the context folded across the recorded runs.
	Compactions        int     `json:"compactions,omitempty"`
	// Ground-truth recall: mean recall over the runs that probed it.
	RecallSum          float64 `json:"-"`
	RecallKnownRuns    int     `json:"recall_known_runs,omitempty"`
	RecallAvg          float64 `json:"recall_avg,omitempty"`
	// Telemetry honesty: how many runs' token figures failed reconciliation.
	UntrustedRuns      int     `json:"untrusted_runs,omitempty"`
	// Step horizon and wall clock.
	Steps              int     `json:"steps,omitempty"`
	TotalWallClockMS   int64   `json:"total_wall_clock_ms,omitempty"`
	AvgWallClockMS     float64 `json:"avg_wall_clock_ms,omitempty"`
}

type state struct {
	Version   int                `json:"version"`
	Runs      []RunMetrics       `json:"runs"`
	Baselines map[string]Summary `json:"baselines,omitempty"`
}

type Store struct {
	mu       sync.Mutex
	path     string
	lockPath string
}

func New(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create evaluation directory: %w", err)
	}
	return &Store{path: path, lockPath: path + ".lock"}, nil
}

func NewStore(path string) (*Store, error) {
	return New(path)
}

func (s *Store) Record(metrics RunMetrics) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withLock(func() error {
		doc, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		if metrics.Tokens < 0 || metrics.Requests < 0 || metrics.Cost < 0 || math.IsNaN(metrics.Cost) || math.IsInf(metrics.Cost, 0) {
			return errors.New("metrics must be non-negative and finite")
		}
		if metrics.ThrashTrips < 0 || metrics.Stalls < 0 || metrics.Compactions < 0 || metrics.Steps < 0 || metrics.WallClockMS < 0 {
			return errors.New("counters must be non-negative")
		}
		if math.IsNaN(metrics.Consistency) || math.IsInf(metrics.Consistency, 0) ||
			math.IsNaN(metrics.RecallScore) || math.IsInf(metrics.RecallScore, 0) {
			return errors.New("scores must be finite")
		}
		if metrics.RecordedAt.IsZero() {
			metrics.RecordedAt = time.Now()
		}
		doc.Runs = append(doc.Runs, metrics)
		return s.saveUnlocked(doc)
	})
}

func (s *Store) RecordRun(id string, metrics RunMetrics) error {
	metrics.ID = id
	return s.Record(metrics)
}

func (s *Store) Runs() ([]RunMetrics, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var runs []RunMetrics
	err := s.withLock(func() error {
		doc, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		runs = append([]RunMetrics(nil), doc.Runs...)
		return nil
	})
	return runs, err
}

func (s *Store) Summary() (Summary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var summary Summary
	err := s.withLock(func() error {
		doc, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		summary = Summarize(doc.Runs)
		return nil
	})
	return summary, err
}

func Summarize(runs []RunMetrics) Summary {
	summary := Summary{TotalRuns: len(runs)}
	for _, run := range runs {
		if run.Success {
			summary.Successes++
		}
		summary.Tokens += run.Tokens
		summary.Requests += run.Requests
		if run.CostKnown || run.Cost > 0 {
			summary.Cost += run.Cost
			summary.KnownCostRuns++
		}
		if run.VerifierKnown {
			summary.VerifierKnownRuns++
			if run.VerifierPass {
				summary.VerifierPasses++
			}
		}
		if run.Consistency > 0 {
			summary.ConsistencySum += run.Consistency
			summary.ConsistencyRuns++
		}
		summary.ThrashTrips += run.ThrashTrips
		summary.Stalls += run.Stalls
		summary.Compactions += run.Compactions
		if run.RecallKnown {
			summary.RecallSum += run.RecallScore
			summary.RecallKnownRuns++
		}
		if run.Untrusted {
			summary.UntrustedRuns++
		}
		summary.Steps += run.Steps
		summary.TotalWallClockMS += run.WallClockMS
	}
	summary = normalizeSummary(summary)
	return summary
}

func (s *Store) SetBaseline(name string, baseline Summary) error {
	if name == "" {
		return errors.New("baseline name is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withLock(func() error {
		doc, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		if doc.Baselines == nil {
			doc.Baselines = make(map[string]Summary)
		}
		doc.Baselines[name] = normalizeSummary(baseline)
		return s.saveUnlocked(doc)
	})
}

func (s *Store) SaveBaseline(name string, baseline Summary) error {
	return s.SetBaseline(name, baseline)
}

func (s *Store) SetBaselineFromRuns(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withLock(func() error {
		doc, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		if doc.Baselines == nil {
			doc.Baselines = make(map[string]Summary)
		}
		doc.Baselines[name] = Summarize(doc.Runs)
		return s.saveUnlocked(doc)
	})
}

func (s *Store) Baseline(name string) (Summary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var baseline Summary
	err := s.withLock(func() error {
		doc, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		value, ok := doc.Baselines[name]
		if !ok {
			return fmt.Errorf("%w: %s", ErrBaselineNotFound, name)
		}
		baseline = normalizeSummary(value)
		return nil
	})
	return baseline, err
}

func (s *Store) GetBaseline(name string) (Summary, error) {
	return s.Baseline(name)
}

func (s *Store) ListBaselines() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	err := s.withLock(func() error {
		doc, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		names = make([]string, 0, len(doc.Baselines))
		for name := range doc.Baselines {
			names = append(names, name)
		}
		sort.Strings(names)
		return nil
	})
	return names, err
}

func (s *Store) Guard(name string, candidate Summary, maxCostPerTask float64) error {
	baseline, err := s.Baseline(name)
	if err != nil {
		return err
	}
	return Guard(candidate, baseline, maxCostPerTask)
}

func (s *Store) Check(name string, candidate Summary, maxCostPerTask float64) error {
	return s.Guard(name, candidate, maxCostPerTask)
}

func Guard(candidate, baseline Summary, maxCostPerTask float64) error {
	return GuardWithConfig(candidate, baseline, GuardConfig{MaxCostPerTask: maxCostPerTask})
}

type GuardConfig struct {
	MaxCostPerTask float64
}

func GuardWithConfig(candidate, baseline Summary, config GuardConfig) error {
	if config.MaxCostPerTask < 0 || math.IsNaN(config.MaxCostPerTask) || math.IsInf(config.MaxCostPerTask, 0) {
		return errors.New("cost per task threshold must be non-negative and finite")
	}
	candidate = normalizeSummary(candidate)
	baseline = normalizeSummary(baseline)
	if candidate.Quality < baseline.Quality {
		return fmt.Errorf("%w: candidate %.6f, baseline %.6f", ErrQualityBelowBaseline, candidate.Quality, baseline.Quality)
	}
	if baseline.KnownCostRuns > 0 && candidate.KnownCostRuns < candidate.TotalRuns {
		return fmt.Errorf("%w: %d of %d tasks have unknown cost", ErrCostUnknown, candidate.TotalRuns-candidate.KnownCostRuns, candidate.TotalRuns)
	}
	if candidate.CostPerTask > config.MaxCostPerTask {
		return fmt.Errorf("%w: candidate %.6f, threshold %.6f", ErrCostPerTaskAboveThreshold, candidate.CostPerTask, config.MaxCostPerTask)
	}
	// A verifier is the one check that measures the work rather than the
	// delivery: when the baseline ran one, a candidate that fails it more
	// often is a regression even if raw success looks equal.
	if baseline.VerifierKnownRuns > 0 && candidate.VerifierRate < baseline.VerifierRate {
		return fmt.Errorf("%w: verifier rate %.6f, baseline %.6f", ErrQualityBelowBaseline, candidate.VerifierRate, baseline.VerifierRate)
	}
	return nil
}

func Check(candidate, baseline Summary, maxCostPerTask float64) error {
	return Guard(candidate, baseline, maxCostPerTask)
}

func normalizeSummary(summary Summary) Summary {
	if summary.TotalRuns > 0 {
		summary.Quality = float64(summary.Successes) / float64(summary.TotalRuns)
		summary.SuccessRate = summary.Quality
		if summary.KnownCostRuns > 0 {
			summary.CostPerTask = summary.Cost / float64(summary.KnownCostRuns)
		}
		if summary.VerifierKnownRuns > 0 {
			summary.VerifierRate = float64(summary.VerifierPasses) / float64(summary.VerifierKnownRuns)
		}
		if summary.ConsistencyRuns > 0 {
			summary.Consistency = summary.ConsistencySum / float64(summary.ConsistencyRuns)
		}
		summary.ThrashRate = float64(summary.ThrashTrips) / float64(summary.TotalRuns)
		if summary.RecallKnownRuns > 0 {
			summary.RecallAvg = summary.RecallSum / float64(summary.RecallKnownRuns)
		}
		if summary.TotalWallClockMS > 0 {
			summary.AvgWallClockMS = float64(summary.TotalWallClockMS) / float64(summary.TotalRuns)
		}
	}
	return summary
}

func (s *Store) loadUnlocked() (*state, error) {
	raw, ok, err := sessiondb.DocLoad(sessiondb.DocName("evaluations", s.path), s.path)
	if err != nil {
		return nil, fmt.Errorf("read evaluation state: %w", err)
	}
	if !ok {
		return &state{Version: schemaVersion, Runs: []RunMetrics{}, Baselines: map[string]Summary{}}, nil
	}
	var doc state
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode evaluation state: %w", err)
	}
	if doc.Version == 0 {
		doc.Version = schemaVersion
	}
	if doc.Runs == nil {
		doc.Runs = []RunMetrics{}
	}
	if doc.Baselines == nil {
		doc.Baselines = map[string]Summary{}
	}
	return &doc, nil
}

func (s *Store) saveUnlocked(doc *state) error {
	doc.Version = schemaVersion
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode evaluation state: %w", err)
	}
	if perr := sessiondb.DocPut(sessiondb.DocName("evaluations", s.path), data); perr == nil {
		return nil
	}
	return atomicWrite(s.path, data)
}

func (s *Store) withLock(fn func() error) error {
	lock, err := flock.Acquire(s.lockPath)
	if err != nil {
		return fmt.Errorf("lock evaluation state: %w", err)
	}
	defer lock.Release()
	return fn()
}

func atomicWrite(path string, data []byte) error {
	return atomicfile.Write(path, data, 0o644)
}
