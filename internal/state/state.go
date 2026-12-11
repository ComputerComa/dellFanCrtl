// Package state holds the runtime snapshot shared by the control loop, the
// reporting integrations and the web UI, so all of them describe the same
// discovered sensor model instead of each re-deriving one.
package state

import (
	"sync"
	"time"

	"dellfanctl/internal/model"
)

// Mode is what the daemon is currently doing with the fans.
type Mode string

const (
	// ModeStarting is the state before the first gate evaluation.
	ModeStarting Mode = "starting"
	// ModeManual means dellfanctl is driving fan speed itself.
	ModeManual Mode = "manual"
	// ModeAutoFallback means the safety fallback handed control back to
	// the iDRAC (over-temperature, failed fan, stale required sensor).
	ModeAutoFallback Mode = "auto_fallback"
	// ModeAutoPending means hardware differs from the approved inventory,
	// so the iDRAC stays in automatic mode until an operator approves.
	ModeAutoPending Mode = "auto_pending"
	// ModeAutoIncomplete means discovery could not fully probe hardware,
	// so the iDRAC stays in automatic mode.
	ModeAutoIncomplete Mode = "auto_incomplete"
)

// Manual reports whether the daemon is actively controlling fan speed.
func (m Mode) Manual() bool { return m == ModeManual }

// SensorReading is one sensor as of the last completed tick.
type SensorReading struct {
	ID      string             `json:"id"`
	Name    string             `json:"name"`
	Class   model.SensorClass  `json:"class"`
	Source  model.SensorSource `json:"source"`
	Unit    string             `json:"unit"`
	Address string             `json:"address"`
	Model   string             `json:"model,omitempty"`
	Serial  string             `json:"serial,omitempty"`

	// Value is the smoothed (EMA) reading the control loop uses; Raw is
	// the last unsmoothed reading.
	Value    float64 `json:"value"`
	Raw      float64 `json:"raw"`
	HasValue bool    `json:"has_value"`
	Stale    bool    `json:"stale"`
	// StaleTicks counts consecutive ticks this sensor could not be read.
	StaleTicks int `json:"stale_ticks"`

	Required bool    `json:"required"`
	WarnC    float64 `json:"warn_c,omitempty"`
	CritC    float64 `json:"crit_c,omitempty"`
	MinRPM   float64 `json:"min_rpm,omitempty"`
}

// GroupReading is one curve group's aggregate as of the last tick.
type GroupReading struct {
	Name        string                `json:"name"`
	Classes     []model.SensorClass   `json:"classes,omitempty"`
	Aggregation model.AggregationMode `json:"aggregation"`
	Enabled     bool                  `json:"enabled"`
	Value       float64               `json:"value"`
	HasValue    bool                  `json:"has_value"`
	FanPct      float64               `json:"fan_pct"`
	Members     []string              `json:"members"`
}

// DriftCounts is the per-category size of a pending inventory change.
type DriftCounts struct {
	Added        int `json:"added"`
	Missing      int `json:"missing"`
	Replaced     int `json:"replaced"`
	Reclassified int `json:"reclassified"`
	Changed      int `json:"changed"`
	Incomplete   int `json:"incomplete"`
}

// Total is the number of findings across every category.
func (d DriftCounts) Total() int {
	return d.Added + d.Missing + d.Replaced + d.Reclassified + d.Changed + d.Incomplete
}

// GateStatus is the result of comparing live hardware against the approved
// inventory. OK is the single value that decides whether manual fan
// control is allowed at all.
type GateStatus struct {
	OK            bool        `json:"ok"`
	Pending       bool        `json:"pending"`
	Incomplete    bool        `json:"incomplete"`
	Reason        string      `json:"reason,omitempty"`
	ProbedAt      time.Time   `json:"probed_at"`
	Approved      bool        `json:"approved"`
	ApprovedAt    time.Time   `json:"approved_at,omitempty"`
	ApprovedBy    string      `json:"approved_by,omitempty"`
	InventoryPath string      `json:"inventory_path,omitempty"`
	Counts        DriftCounts `json:"counts"`
	Lines         []string    `json:"lines,omitempty"`

	// Sensors is the effective sensor set to control when OK is true:
	// approved inventory with policy overrides applied.
	Sensors []model.Sensor `json:"-"`
}

// Blocked reports whether the gate is currently withholding manual control.
func (g GateStatus) Blocked() bool { return !g.OK }

// Snapshot is a complete, self-consistent picture of one control tick.
type Snapshot struct {
	Time time.Time `json:"time"`
	Host string    `json:"host,omitempty"`

	Mode   Mode   `json:"mode"`
	Reason string `json:"reason,omitempty"`

	PWMDesired   float64 `json:"pwm_desired"`
	PWMCommanded float64 `json:"pwm_commanded"`
	HasPWM       bool    `json:"has_pwm"`

	Fallback            bool `json:"fallback"`
	PendingApproval     bool `json:"pending_approval"`
	DiscoveryIncomplete bool `json:"discovery_incomplete"`

	Sensors []SensorReading `json:"sensors"`
	Groups  []GroupReading  `json:"groups"`
	Gate    GateStatus      `json:"gate"`
}

// Store keeps the latest snapshot for readers (web UI, status file, ad-hoc
// API callers). Writes come from the control loop; reads are lock-free
// enough to never stall a tick.
type Store struct {
	mu     sync.RWMutex
	latest Snapshot
	has    bool
	seq    uint64
}

// NewStore returns an empty store.
func NewStore() *Store { return &Store{} }

// Publish records snap as the latest snapshot.
func (s *Store) Publish(snap Snapshot) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.latest = snap
	s.has = true
	s.seq++
	s.mu.Unlock()
}

// Latest returns the most recent snapshot, if any.
func (s *Store) Latest() (Snapshot, bool) {
	if s == nil {
		return Snapshot{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.latest, s.has
}

// Seq is a counter incremented on every publish; readers use it to tell
// whether anything changed.
func (s *Store) Seq() uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.seq
}
