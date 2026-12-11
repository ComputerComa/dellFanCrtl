package control

import (
	"context"
	"fmt"
	"testing"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/state"
)

// fakeGate returns canned gate statuses so the control loop's reaction to
// drift can be tested without touching hardware.
type fakeGate struct {
	status state.GateStatus
	err    error
	calls  int
}

func (f *fakeGate) Evaluate(context.Context) (state.GateStatus, error) {
	f.calls++
	return f.status, f.err
}

func gateConfig() *model.Config {
	cfg := testConfig()
	cfg.Sensors = nil // v2: sensors come from the gate (approved inventory)
	cfg.Groups = []model.Group{
		{Name: "cpu", Classes: []model.SensorClass{model.ClassCPU}, Aggregation: model.AggMax, Enabled: true,
			Curve: []model.CurvePoint{{TempC: 30, FanPct: 20}, {TempC: 80, FanPct: 100}}},
	}
	return cfg
}

func approvedSensors() []model.Sensor {
	return []model.Sensor{
		{ID: "cpu1", Name: "CPU1", Class: model.ClassCPU, Source: model.SourceIPMI, IPMIName: "Temp", Occurrence: 1, CritC: 90},
		{ID: "fan1", Name: "Fan1", Class: model.ClassFanRPM, Source: model.SourceIPMI, IPMIName: "Fan1 RPM", MinRPM: 500},
	}
}

func okGateStatus() state.GateStatus {
	return state.GateStatus{OK: true, Approved: true, Sensors: approvedSensors(), ProbedAt: timeNow()}
}

func newGatedController(cfg *model.Config, gate Gate) (*Controller, *state.Store) {
	store := state.NewStore()
	c := NewWithOptions(cfg, nil, Options{DryRun: true, Gate: gate, VerifyInterval: timeHour, Store: store})
	return c, store
}

func TestGateBlocksManualControlWhenPending(t *testing.T) {
	gate := &fakeGate{status: state.GateStatus{
		Pending: true, Reason: "hardware differs from the approved inventory",
		Lines: []string{"+ added Disk 5"}, ProbedAt: timeNow(),
	}}
	c, store := newGatedController(gateConfig(), gate)

	c.applyTick(context.Background())

	if c.manualActive {
		t.Fatal("manual fan control must not be entered while approval is pending")
	}
	if !c.autoActive {
		t.Fatal("the iDRAC must be left in automatic mode")
	}
	if c.commandedPct != -1 {
		t.Fatalf("no fan speed may be commanded while pending, got %v", c.commandedPct)
	}
	snap, ok := store.Latest()
	if !ok {
		t.Fatal("expected a snapshot to be published")
	}
	if snap.Mode != state.ModeAutoPending {
		t.Fatalf("mode = %q, want auto_pending", snap.Mode)
	}
	if !snap.PendingApproval || snap.Gate.Reason == "" {
		t.Fatalf("pending state must be reported clearly: %+v", snap.Gate)
	}
}

func TestGateBlocksManualControlWhenDiscoveryIncomplete(t *testing.T) {
	gate := &fakeGate{status: state.GateStatus{
		Incomplete: true, Reason: "smartctl scan failed", ProbedAt: timeNow(),
	}}
	c, store := newGatedController(gateConfig(), gate)

	c.applyTick(context.Background())

	if c.manualActive {
		t.Fatal("an incomplete probe must not allow manual control")
	}
	snap, _ := store.Latest()
	if snap.Mode != state.ModeAutoIncomplete {
		t.Fatalf("mode = %q, want auto_incomplete", snap.Mode)
	}
}

func TestGateErrorFailsClosed(t *testing.T) {
	gate := &fakeGate{err: fmt.Errorf("ipmitool exploded")}
	c, _ := newGatedController(gateConfig(), gate)

	c.applyTick(context.Background())

	if c.manualActive {
		t.Fatal("a gate error must never allow manual control")
	}
	if !c.autoActive {
		t.Fatal("the iDRAC must be left in automatic mode on a gate error")
	}
}

func TestGateAllowsManualControlWhenApproved(t *testing.T) {
	gate := &fakeGate{status: okGateStatus()}
	c, store := newGatedController(gateConfig(), gate)

	c.applyTick(context.Background())

	if !c.manualActive {
		t.Fatal("expected manual control once the inventory matches")
	}
	// Membership follows the approved inventory, not the policy file.
	if len(c.groups) != 1 || len(c.groups[0].SensorIDs) != 1 || c.groups[0].SensorIDs[0] != "cpu1" {
		t.Fatalf("group membership was not resolved from the approved inventory: %+v", c.groups)
	}
	if !c.sensors[0].Required {
		t.Fatal("a sensor driving an enabled group must be required")
	}
	if !c.sensors[1].Required {
		t.Fatal("fan RPM sensors must always be required")
	}

	c.recordReading(c.states["cpu1"], 55)
	c.recordReading(c.states["fan1"], 5000)
	c.applyTick(context.Background())
	if c.commandedPct <= 0 {
		t.Fatalf("expected a commanded fan speed, got %v", c.commandedPct)
	}
	snap, _ := store.Latest()
	if snap.Mode != state.ModeManual {
		t.Fatalf("mode = %q, want manual", snap.Mode)
	}
}

func TestGateClosingHandsControlBackToIDRAC(t *testing.T) {
	gate := &fakeGate{status: okGateStatus()}
	c, _ := newGatedController(gateConfig(), gate)
	c.applyTick(context.Background())
	if !c.manualActive {
		t.Fatal("setup: expected manual control")
	}

	gate.status = state.GateStatus{Pending: true, Reason: "drive replaced", ProbedAt: timeNow()}
	c.InvalidateGate()
	c.applyTick(context.Background())

	if c.manualActive {
		t.Fatal("a newly detected drift must hand control back to the iDRAC")
	}
	if !c.autoActive {
		t.Fatal("expected automatic mode to be re-asserted")
	}
	if c.commandedPct != -1 {
		t.Fatalf("commanded speed must be forgotten, got %v", c.commandedPct)
	}
}

func TestGateReEvaluatesOnlyWhenInvalidatedOrIntervalElapsed(t *testing.T) {
	gate := &fakeGate{status: okGateStatus()}
	c, _ := newGatedController(gateConfig(), gate)

	c.applyTick(context.Background())
	c.applyTick(context.Background())
	if gate.calls != 1 {
		t.Fatalf("expected the gate to be evaluated once within the verify interval, got %d calls", gate.calls)
	}

	c.InvalidateGate()
	c.applyTick(context.Background())
	if gate.calls != 2 {
		t.Fatalf("invalidation must force a re-probe, got %d calls", gate.calls)
	}
}

func timeNow() time.Time { return time.Now() }

const timeHour = time.Hour
