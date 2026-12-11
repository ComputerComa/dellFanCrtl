// Package control implements the auto-mode loop: poll sensors, smooth
// readings, compute a fan curve target, ramp toward it gradually, and fail
// safe back to the iDRAC's own automatic control if anything looks wrong.
//
// On top of that it enforces the inventory gate: manual fan control is
// only ever entered while a fresh hardware probe matches the
// operator-approved inventory (see internal/inventory). Anything else -
// drift, an incomplete probe, or no approval at all - keeps the iDRAC in
// automatic mode while the daemon keeps polling, publishing readings and
// reporting the pending state.
package control

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"dellfanctl/internal/curve"
	"dellfanctl/internal/ipmi"
	"dellfanctl/internal/model"
	"dellfanctl/internal/prometheus"
	"dellfanctl/internal/reporting"
	"dellfanctl/internal/smart"
	"dellfanctl/internal/state"
	"dellfanctl/internal/statsd"
)

// hookTimeout bounds an on_fallback_cmd/on_recover_cmd invocation, matching
// execx's default for external commands elsewhere in this codebase.
const hookTimeout = 10 * time.Second

// Gate decides whether manual fan control is currently allowed, by probing
// hardware and comparing it against the approved inventory.
type Gate interface {
	// Evaluate returns the current gate status. An error is treated as
	// "not allowed" - failing closed is the only safe default for
	// something that decides whether we may take over the fans.
	Evaluate(ctx context.Context) (state.GateStatus, error)
}

// sensorState tracks the smoothing/staleness state for one configured
// sensor across ticks.
type sensorState struct {
	ema        float64
	emaInit    bool
	lastRaw    float64
	haveRaw    bool
	staleTicks int
}

// Options configures a Controller. The zero value is the pre-v2 behaviour:
// no gate, no shared state, no structured sinks.
type Options struct {
	DryRun bool
	// Gate, when set, must report OK before manual control is entered and
	// is re-evaluated every VerifyInterval (and immediately whenever
	// InvalidateGate is called).
	Gate           Gate
	VerifyInterval time.Duration
	// Store receives every completed tick, for the web UI and any other
	// in-process reader.
	Store *state.Store
	// Sinks receive every completed tick (MQTT, Zabbix, ...).
	Sinks []reporting.Sink
	// StatusPath, when set, is where a JSON status snapshot is written for
	// headless inspection.
	StatusPath string
	// Host is reported in snapshots; defaults to the hostname.
	Host string
}

// Controller runs the poll/compute/apply loop described in package docs.
type Controller struct {
	cfg    *model.Config
	log    *slog.Logger
	dryRun bool

	// sensors/groups are the *effective* runtime view: approved inventory
	// with policy overrides applied, and groups resolved against it. For a
	// controller built without a gate they are simply cfg.Sensors and
	// cfg.Groups.
	sensors []model.Sensor
	groups  []model.Group
	states  map[string]*sensorState

	gate           Gate
	verifyInterval time.Duration
	gateStatus     state.GateStatus
	gateEvaluated  bool
	gateDirty      bool
	lastGateEval   time.Time

	statsd     *statsd.Publisher
	prometheus *prometheus.Exporter
	store      *state.Store
	sinks      []reporting.Sink
	statusPath string
	host       string

	// autoActive tracks whether we believe the BMC is in automatic mode,
	// so the (idempotent but not free) auto-mode command is only re-sent
	// when it could actually make a difference.
	autoActive     bool
	manualActive   bool
	fallbackActive bool
	fallbackReason string
	goodTicks      int
	commandedPct   float64 // -1 == unknown/unset
	belowHold      int
	consecutiveErr int

	lastStatusWrite time.Time
	lastStatusMode  state.Mode
	lastAutoSafety  string

	// mu serializes a tick against policy reloads from the web UI.
	mu sync.Mutex

	hookWG sync.WaitGroup
}

// New builds a Controller for cfg. log may be nil to use slog's default
// logger. dryRun, when true, logs every ipmitool action it would take
// without executing it.
//
// This is the pre-v2 constructor: with no gate, the controller trusts cfg's
// sensor list and never blocks manual control. New code should use
// NewWithOptions.
func New(cfg *model.Config, log *slog.Logger, dryRun bool) *Controller {
	return NewWithOptions(cfg, log, Options{DryRun: dryRun})
}

// NewWithOptions builds a Controller with the inventory gate and shared
// state wired in.
func NewWithOptions(cfg *model.Config, log *slog.Logger, opts Options) *Controller {
	if log == nil {
		log = slog.Default()
	}
	host := opts.Host
	if host == "" {
		host, _ = os.Hostname()
	}
	states := make(map[string]*sensorState, len(cfg.Sensors))
	for _, s := range cfg.Sensors {
		states[s.ID] = &sensorState{}
	}
	c := &Controller{
		cfg:            cfg,
		log:            log,
		dryRun:         opts.DryRun,
		sensors:        cfg.Sensors,
		groups:         cfg.Groups,
		states:         states,
		gate:           opts.Gate,
		verifyInterval: opts.VerifyInterval,
		store:          opts.Store,
		sinks:          opts.Sinks,
		statusPath:     opts.StatusPath,
		host:           host,
		commandedPct:   -1,
	}
	if c.verifyInterval <= 0 {
		c.verifyInterval = 15 * time.Minute
	}
	return c
}

// Run drives the control loop until ctx is canceled (SIGINT/SIGTERM should
// cancel it upstream) or an unrecoverable error occurs. If once is true, it
// performs exactly one tick and returns instead of looping. On exit it
// reverts fan control to the iDRAC automatic algorithm unless the config
// disables that (Safety.RevertOnExit=false).
func (c *Controller) Run(ctx context.Context, once bool) error {
	if !c.cfg.HasEnabledGroups() {
		return fmt.Errorf("config has no enabled groups; nothing would drive the fan curve (edit the config or re-run discover)")
	}

	pub, err := statsd.New(c.cfg.StatsD)
	if err != nil {
		c.log.Warn("could not start StatsD publisher", "error", err)
	}
	c.statsd = pub
	defer pub.Close()

	exporter, err := prometheus.Start(c.cfg.Prometheus, c.log)
	if err != nil {
		c.log.Warn("could not start Prometheus exporter", "error", err)
	}
	c.prometheus = exporter
	defer exporter.Close()

	defer c.closeSinks()

	c.mu.Lock()
	c.evaluateGate(ctx)
	allowed := c.gate == nil || c.gateStatus.OK
	if allowed {
		if err := c.enterManual(ctx); err != nil {
			c.mu.Unlock()
			return err
		}
	} else {
		c.holdAuto(ctx)
	}
	c.mu.Unlock()

	defer c.revertOnExit()

	// Don't let the process exit out from under a still-running
	// on_fallback_cmd/on_recover_cmd (each is itself bounded by
	// hookTimeout, so this can't hang shutdown).
	defer c.hookWG.Wait()

	if once {
		c.tick(ctx)
		return nil
	}

	// Tick once immediately rather than waiting a full poll interval, so
	// readings, metrics, the status file and the web UI reflect reality as
	// soon as the daemon is up - especially important when the gate is
	// holding us in automatic mode and the operator is looking for the
	// pending-state report.
	c.tick(ctx)

	interval := time.Duration(c.cfg.PollInterval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	c.log.Info("dellfanctl running", "poll_interval", interval, "dry_run", c.dryRun)
	for {
		select {
		case <-ctx.Done():
			c.log.Info("shutting down")
			return nil
		case <-ticker.C:
			c.tick(ctx)
		}
	}
}

func (c *Controller) closeSinks() {
	for _, sink := range c.sinks {
		if err := sink.Close(); err != nil {
			c.log.Warn("reporting sink closed with error", "sink", sink.Name(), "error", err)
		}
	}
}

// SetSinks swaps the structured reporting sinks (used when reporting
// settings change at runtime). The caller owns closing the old sinks.
func (c *Controller) SetSinks(sinks []reporting.Sink) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sinks = sinks
}

// InvalidateGate forces the next tick to re-probe hardware immediately
// rather than waiting for the verify interval. Called after an operator
// approves an inventory change or edits policy.
func (c *Controller) InvalidateGate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gateDirty = true
}

// Reconfigure applies a reloaded policy file (curves, thresholds,
// reporting) to a running controller without losing smoothing state.
func (c *Controller) Reconfigure(cfg *model.Config) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	old := c.cfg
	c.cfg = cfg

	if old.StatsD != cfg.StatsD {
		if c.statsd != nil {
			c.statsd.Close()
		}
		pub, err := statsd.New(cfg.StatsD)
		if err != nil {
			c.log.Warn("could not restart StatsD publisher", "error", err)
		}
		c.statsd = pub
	}
	if old.Prometheus != cfg.Prometheus {
		if c.prometheus != nil {
			c.prometheus.Close()
		}
		exporter, err := prometheus.Start(cfg.Prometheus, c.log)
		if err != nil {
			c.log.Warn("could not restart Prometheus exporter", "error", err)
		}
		c.prometheus = exporter
	}

	if c.gate == nil {
		c.applySensors(cfg.Sensors)
	} else {
		// Group membership and overrides may have changed; re-probe now so
		// the change takes effect (and is re-checked) immediately.
		c.gateDirty = true
	}
	return nil
}

// SetStatusPath updates where the headless status snapshot is written. The
// path is resolved by the caller (it may be derived from the policy file's
// location), so it is not taken from cfg directly.
func (c *Controller) SetStatusPath(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statusPath = path
}

// evaluateGate probes hardware and records whether manual control is
// allowed. It must be called with c.mu held.
func (c *Controller) evaluateGate(ctx context.Context) {
	if c.gate == nil {
		return
	}
	status, err := c.gate.Evaluate(ctx)
	if err != nil {
		status = state.GateStatus{
			Incomplete: true,
			Reason:     fmt.Sprintf("discovery failed: %v", err),
			ProbedAt:   time.Now(),
		}
	}
	prev := c.gateStatus
	c.gateStatus = status
	c.lastGateEval = time.Now()
	c.gateDirty = false

	if status.OK {
		c.applySensors(status.Sensors)
	}

	switch {
	case !c.gateEvaluated:
		c.gateEvaluated = true
		if status.OK {
			c.log.Info("hardware matches the approved inventory; manual fan control allowed",
				"sensors", len(status.Sensors), "inventory", status.InventoryPath)
		} else {
			c.log.Error("NOT entering manual fan control: iDRAC stays in automatic mode",
				"reason", status.Reason, "pending_approval", status.Pending,
				"incomplete", status.Incomplete, "drift", status.Counts.Total())
			for _, line := range status.Lines {
				c.log.Error("inventory drift", "detail", line)
			}
			c.runHookAsync("pending", c.cfg.Safety.OnPendingCmd, status.Reason)
		}
	case prev.OK && !status.OK:
		c.log.Error("hardware no longer matches the approved inventory; returning fan control to the iDRAC",
			"reason", status.Reason, "drift", status.Counts.Total())
		for _, line := range status.Lines {
			c.log.Error("inventory drift", "detail", line)
		}
		c.runHookAsync("pending", c.cfg.Safety.OnPendingCmd, status.Reason)
	case !prev.OK && status.OK:
		c.log.Info("hardware matches the approved inventory again", "sensors", len(status.Sensors))
		c.runHookAsync("recover", c.cfg.Safety.OnRecoverCmd, "")
	case !status.OK && prev.Reason != status.Reason:
		c.log.Warn("pending state changed", "reason", status.Reason, "drift", status.Counts.Total())
	}
}

// applySensors rebuilds the effective sensor set and group membership from
// the approved inventory plus policy. Must be called with c.mu held.
func (c *Controller) applySensors(sensors []model.Sensor) {
	effective, err := model.ApplyOverrides(sensors, c.cfg.SensorOverrides)
	if err != nil {
		c.log.Error("invalid sensor_overrides; keeping previous sensors", "error", err)
		return
	}
	groups, unresolved := model.ResolveGroups(c.cfg.Groups, effective)
	for _, ref := range unresolved {
		c.log.Warn("group references a sensor that is not in the approved inventory", "reference", ref)
	}
	model.MarkRequired(effective, groups, c.cfg.SensorOverrides)

	states := make(map[string]*sensorState, len(effective))
	for _, s := range effective {
		if existing, ok := c.states[s.ID]; ok {
			states[s.ID] = existing
		} else {
			states[s.ID] = &sensorState{}
		}
	}
	c.sensors = effective
	c.groups = groups
	c.states = states
}

func (c *Controller) enterManual(ctx context.Context) error {
	if c.dryRun {
		c.log.Info("[dry-run] would enter manual fan control")
		c.manualActive, c.autoActive = true, false
		return nil
	}
	c.log.Info("entering manual fan control")
	if err := ipmi.SetManualMode(ctx, c.cfg.IpmitoolPath, c.cfg.Dell); err != nil {
		return err
	}
	c.manualActive, c.autoActive = true, false
	return nil
}

// holdAuto makes sure the iDRAC is in automatic mode and that we are not
// commanding fan speed. Must be called with c.mu held.
func (c *Controller) holdAuto(ctx context.Context) {
	if c.autoActive && !c.manualActive {
		return
	}
	if c.manualActive {
		c.log.Error("handing fan control back to the iDRAC", "reason", c.gateStatus.Reason)
	}
	c.setAutoMode(ctx)
	c.manualActive = false
	c.fallbackActive = false
	c.fallbackReason = ""
	c.commandedPct = -1
	c.belowHold = 0
}

// reportSafetyWhileAuto logs a safety condition that is present while the
// iDRAC is running its own curve. No fan action is taken - the iDRAC is
// already in charge - but an over-temperature sensor or a dead fan should
// not go unnoticed just because an inventory approval is pending. Logged on
// change only, so it cannot flood a busy loop.
func (c *Controller) reportSafetyWhileAuto() {
	reason := c.safetyTrip()
	if reason == c.lastAutoSafety {
		return
	}
	c.lastAutoSafety = reason
	if reason == "" {
		c.log.Info("safety conditions cleared while the iDRAC is in automatic mode")
		return
	}
	c.log.Error("safety condition present while the iDRAC is in automatic mode", "reason", reason)
}

func (c *Controller) setAutoMode(ctx context.Context) {
	if c.dryRun {
		c.log.Info("[dry-run] would return fan control to iDRAC")
		c.autoActive = true
		return
	}
	if err := ipmi.SetAutoMode(ctx, c.cfg.IpmitoolPath, c.cfg.Dell); err != nil {
		c.log.Error("failed to switch to automatic fan control", "error", err)
		return
	}
	c.autoActive = true
}

// revertOnExit hands control back to the iDRAC on the way out. It uses a
// fresh, short-lived context since the caller's ctx is likely already
// canceled by the time defer runs.
func (c *Controller) revertOnExit() {
	if !c.cfg.Safety.RevertOnExit {
		return
	}
	if c.dryRun {
		c.log.Info("[dry-run] would return fan control to iDRAC on exit")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c.log.Info("returning fan control to iDRAC before exit")
	if err := ipmi.SetAutoMode(ctx, c.cfg.IpmitoolPath, c.cfg.Dell); err != nil {
		c.log.Error("failed to return fan control to iDRAC on exit; check hardware manually", "error", err)
	}
}

// poll reads every enabled sensor (IPMI in one batched call, SMART disks
// concurrently since each is a separate subprocess) and updates c.states.
func (c *Controller) poll(ctx context.Context) {
	ipmiSensors, ipmiErr := ipmi.ListSensors(ctx, c.cfg.IpmitoolPath)
	// Keyed by name to a slice in ipmitool's reported order, since some
	// boards report multiple sensors under the exact same name (e.g. two
	// sensors both named "Temp" for CPU1/CPU2); Sensor.Occurrence (set at
	// discovery time, see discover.go) picks the right one out of the
	// slice. This must count every row exactly as discovery did, so it is
	// built before any filtering.
	var ipmiByName map[string][]ipmi.Sensor
	if ipmiErr == nil {
		ipmiByName = make(map[string][]ipmi.Sensor, len(ipmiSensors))
		for _, s := range ipmiSensors {
			ipmiByName[s.Name] = append(ipmiByName[s.Name], s)
		}
	} else {
		c.log.Warn("ipmi sensor poll failed", "error", ipmiErr)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex // guards c.states writes from SMART goroutines

	for _, sc := range c.sensors {
		if sc.Disabled {
			continue
		}
		st := c.states[sc.ID]
		if st == nil {
			continue
		}
		switch sc.Source {
		case model.SourceIPMI:
			if ipmiByName == nil {
				c.markStale(st)
				continue
			}
			occ := sc.Occurrence
			if occ < 1 {
				occ = 1
			}
			rows := ipmiByName[sc.IPMIName]
			if occ > len(rows) || !rows[occ-1].HasReading {
				c.markStale(st)
				continue
			}
			c.recordReading(st, rows[occ-1].Reading)
		case model.SourceSMART:
			sc := sc
			wg.Add(1)
			go func() {
				defer wg.Done()
				temp, err := smart.ReadTemp(ctx, c.cfg.SmartctlPath, sc.Device, sc.DeviceType)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					c.log.Warn("smart poll failed", "sensor", sc.ID, "error", err)
					c.markStale(st)
					return
				}
				c.recordReading(st, temp)
			}()
		}
	}
	wg.Wait()

	if ipmiErr != nil {
		c.consecutiveErr++
	} else {
		c.consecutiveErr = 0
	}
}

func (c *Controller) recordReading(st *sensorState, raw float64) {
	st.lastRaw = raw
	st.haveRaw = true
	st.staleTicks = 0
	if !st.emaInit {
		st.ema = raw
		st.emaInit = true
	} else {
		a := c.cfg.Smoothing.EMAAlpha
		st.ema = a*raw + (1-a)*st.ema
	}
}

func (c *Controller) markStale(st *sensorState) {
	st.staleTicks++
}

// safetyTrip returns a non-empty reason if any required sensor currently
// warrants handing control back to the iDRAC.
func (c *Controller) safetyTrip() string {
	if c.consecutiveErr >= c.cfg.Safety.MaxConsecutiveErrors {
		return fmt.Sprintf("ipmi sensor polling failed %d times in a row", c.consecutiveErr)
	}
	for _, sc := range c.sensors {
		if sc.Disabled {
			continue
		}
		st := c.states[sc.ID]
		if st == nil {
			continue
		}
		if sc.Required && st.staleTicks > c.cfg.Safety.MaxConsecutiveErrors {
			return fmt.Sprintf("required sensor %q unreadable for %d ticks", sc.Name, st.staleTicks)
		}
		if !st.haveRaw {
			continue
		}
		switch sc.Class {
		case model.ClassFanRPM:
			if sc.MinRPM > 0 && st.lastRaw < sc.MinRPM {
				return fmt.Sprintf("fan sensor %q reads %.0f RPM, below minimum %.0f (possible fan failure)", sc.Name, st.lastRaw, sc.MinRPM)
			}
		case model.ClassCPU, model.ClassInlet, model.ClassExhaust, model.ClassBoard, model.ClassDisk:
			crit := sc.CritC
			if crit <= 0 {
				crit = c.cfg.Safety.GlobalCritC
			}
			if crit > 0 && st.lastRaw >= crit {
				return fmt.Sprintf("sensor %q at %.1fC reached critical threshold %.1fC", sc.Name, st.lastRaw, crit)
			}
		}
	}
	return ""
}

// safetyClear reports whether every condition that could have tripped
// safetyTrip has cleared with hysteresis margin, i.e. it's safe to resume
// manual control.
func (c *Controller) safetyClear() bool {
	if c.consecutiveErr > 0 {
		return false
	}
	for _, sc := range c.sensors {
		if sc.Disabled {
			continue
		}
		st := c.states[sc.ID]
		if st == nil {
			continue
		}
		if sc.Required && (st.staleTicks > 0 || !st.haveRaw) {
			return false
		}
		switch sc.Class {
		case model.ClassFanRPM:
			if sc.MinRPM > 0 && st.haveRaw && st.lastRaw < sc.MinRPM {
				return false
			}
		case model.ClassCPU, model.ClassInlet, model.ClassExhaust, model.ClassBoard, model.ClassDisk:
			crit := sc.CritC
			if crit <= 0 {
				crit = c.cfg.Safety.GlobalCritC
			}
			if crit > 0 && st.haveRaw && st.lastRaw >= crit-c.cfg.Safety.RecoverHysteresisC {
				return false
			}
		}
	}
	return true
}

func (c *Controller) aggregate(g model.Group) (float64, bool) {
	var vals []float64
	for _, id := range g.SensorIDs {
		st, ok := c.states[id]
		if !ok || !st.emaInit {
			continue
		}
		vals = append(vals, st.ema)
	}
	if len(vals) == 0 {
		return 0, false
	}
	switch g.Aggregation {
	case model.AggMax:
		m := vals[0]
		for _, v := range vals[1:] {
			if v > m {
				m = v
			}
		}
		return m, true
	case model.AggMin:
		m := vals[0]
		for _, v := range vals[1:] {
			if v < m {
				m = v
			}
		}
		return m, true
	default: // avg
		sum := 0.0
		for _, v := range vals {
			sum += v
		}
		return sum / float64(len(vals)), true
	}
}

// isTempClass reports whether a sensor class reports a Celsius reading.
func isTempClass(c model.SensorClass) bool {
	switch c {
	case model.ClassCPU, model.ClassInlet, model.ClassExhaust, model.ClassBoard, model.ClassDisk, model.ClassMemory:
		return true
	}
	return false
}

// runHookAsync fires cmdline (via `/bin/sh -c`) in its own goroutine, never
// blocking the caller (the tick that just decided to engage/clear the
// safety fallback) regardless of how slow or broken the command is.
// Deliberately runs in dry-run too: a notification hook has no effect on
// hardware, and dry-run is exactly when someone would want to safely test
// it fires correctly.
func (c *Controller) runHookAsync(event, cmdline, reason string) {
	if cmdline == "" {
		return
	}
	node := c.host
	if node == "" {
		node, _ = os.Hostname()
	}
	if node == "" {
		node = "dellfanctl"
	}
	env := append(os.Environ(),
		"DELLFANCTL_EVENT="+event,
		"DELLFANCTL_NODE="+node,
		"DELLFANCTL_TIME="+time.Now().Format(time.RFC3339),
	)
	if reason != "" {
		env = append(env, "DELLFANCTL_REASON="+reason)
	}

	c.hookWG.Add(1)
	go func() {
		defer c.hookWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), hookTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", cmdline)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			c.log.Warn("notification hook failed", "event", event, "error", err, "output", string(out))
			return
		}
		c.log.Info("notification hook ran", "event", event)
	}()
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// tick runs one full poll/decide/apply cycle.
func (c *Controller) tick(ctx context.Context) {
	c.poll(ctx)
	c.applyTick(ctx)
}

func (c *Controller) applyTick(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var summary map[string]float64
	desired, commanded := -1.0, -1.0
	if c.publishes() {
		defer func() { c.publishTelemetry(summary, desired, commanded) }()
	}

	// The inventory gate comes before everything else: nothing below this
	// point may touch fan speed unless live hardware matches the approved
	// inventory right now.
	if c.gate != nil {
		if c.gateDirty || c.lastGateEval.IsZero() || time.Since(c.lastGateEval) >= c.verifyInterval {
			c.evaluateGate(ctx)
		}
		if !c.gateStatus.OK {
			c.holdAuto(ctx)
			c.reportSafetyWhileAuto()
			return
		}
		if !c.manualActive {
			if err := c.enterManual(ctx); err != nil {
				c.log.Error("failed to enter manual fan control", "error", err)
				return
			}
		}
	}

	if reason := c.safetyTrip(); reason != "" {
		if !c.fallbackActive {
			c.log.Error("SAFETY FALLBACK: returning fan control to iDRAC", "reason", reason)
			c.setAutoMode(ctx)
			c.manualActive = false
			c.fallbackActive = true
			c.fallbackReason = reason
			c.commandedPct = -1
			c.goodTicks = 0
			c.runHookAsync("fallback", c.cfg.Safety.OnFallbackCmd, reason)
		}
		return
	}

	if c.fallbackActive {
		if c.safetyClear() {
			c.goodTicks++
			c.log.Info("conditions recovering", "good_ticks", c.goodTicks, "need", c.cfg.Safety.RecoverGoodTicks)
			if c.goodTicks >= c.cfg.Safety.RecoverGoodTicks {
				c.log.Info("resuming manual fan control")
				if err := c.enterManual(ctx); err != nil {
					c.log.Error("failed to resume manual fan control", "error", err)
					return
				}
				c.fallbackActive = false
				c.fallbackReason = ""
				c.goodTicks = 0
				c.belowHold = 0
				c.runHookAsync("recover", c.cfg.Safety.OnRecoverCmd, "")
			}
		} else {
			c.goodTicks = 0
		}
		return
	}

	target := 0.0
	haveAny := false
	summary = make(map[string]float64, len(c.groups))
	for _, g := range c.groups {
		if !g.Enabled {
			continue
		}
		agg, ok := c.aggregate(g)
		if !ok {
			c.log.Warn("group has no readable sensors this tick; skipping its contribution", "group", g.Name)
			continue
		}
		pct := curve.Interpolate(g.Curve, agg)
		summary[g.Name] = agg
		if pct > target {
			target = pct
		}
		haveAny = true
	}
	if !haveAny {
		c.log.Warn("no enabled group produced a reading this tick; holding last commanded speed")
		return
	}
	target = clamp(target, c.cfg.Smoothing.MinFanPct, c.cfg.Smoothing.MaxFanPct)

	newPct := c.rampToward(target)
	desired, commanded = round1(target), round1(newPct)
	c.log.Info("tick", "groups", summary, "desired_pct", desired, "commanded_pct", commanded)

	if c.commandedPct < 0 || math.Abs(newPct-c.commandedPct) >= c.cfg.Smoothing.MinChangePct {
		if c.dryRun {
			c.log.Info("[dry-run] would set fan speed", "pct", round1(newPct))
		} else if err := ipmi.SetFanPercent(ctx, c.cfg.IpmitoolPath, c.cfg.Dell, int(math.Round(newPct))); err != nil {
			c.log.Error("failed to set fan speed", "error", err)
		}
	}
	c.commandedPct = newPct
}

// rampToward moves c.commandedPct toward desired by at most one tick's step
// limit, holding steady on decreases until RampDownHoldTicks consecutive
// ticks have asked for a lower speed (anti-flapping).
func (c *Controller) rampToward(desired float64) float64 {
	sm := c.cfg.Smoothing
	if c.commandedPct < 0 {
		c.belowHold = 0
		return clamp(desired, sm.MinFanPct, sm.MaxFanPct)
	}
	delta := desired - c.commandedPct
	var next float64
	switch {
	case delta > 0:
		c.belowHold = 0
		next = c.commandedPct + math.Min(delta, sm.MaxStepUpPct)
	case delta < 0:
		c.belowHold++
		if c.belowHold >= sm.RampDownHoldTicks {
			next = c.commandedPct + math.Max(delta, -sm.MaxStepDownPct)
		} else {
			next = c.commandedPct
		}
	default:
		c.belowHold = 0
		next = c.commandedPct
	}
	return clamp(next, sm.MinFanPct, sm.MaxFanPct)
}

// mode reports what the daemon is doing with the fans and why.
func (c *Controller) mode() (state.Mode, string) {
	switch {
	case c.gate != nil && c.gateStatus.Incomplete:
		return state.ModeAutoIncomplete, c.gateStatus.Reason
	case c.gate != nil && c.gateStatus.Pending:
		return state.ModeAutoPending, c.gateStatus.Reason
	case c.fallbackActive:
		return state.ModeAutoFallback, c.fallbackReason
	case c.manualActive:
		return state.ModeManual, ""
	default:
		return state.ModeStarting, ""
	}
}

// snapshot renders the shared state picture for one completed tick.
func (c *Controller) snapshot(summary map[string]float64, desired, commanded float64) state.Snapshot {
	mode, reason := c.mode()
	snap := state.Snapshot{
		Time:                time.Now(),
		Host:                c.host,
		Mode:                mode,
		Reason:              reason,
		PWMDesired:          desired,
		PWMCommanded:        commanded,
		HasPWM:              desired >= 0 && commanded >= 0,
		Fallback:            c.fallbackActive,
		PendingApproval:     c.gateStatus.Pending,
		DiscoveryIncomplete: c.gateStatus.Incomplete,
		Gate:                c.gateStatus,
	}

	for _, s := range c.sensors {
		reading := state.SensorReading{
			ID: s.ID, Name: s.Name, Class: s.Class, Source: s.Source,
			Unit: s.Unit(), Address: s.Address(), Model: s.Model, Serial: s.Serial,
			Required: s.Required, WarnC: s.WarnC, CritC: s.CritC, MinRPM: s.MinRPM,
		}
		if st := c.states[s.ID]; st != nil {
			reading.Value = st.ema
			reading.Raw = st.lastRaw
			reading.HasValue = st.emaInit && st.haveRaw
			reading.StaleTicks = st.staleTicks
			reading.Stale = st.staleTicks > 0
		}
		snap.Sensors = append(snap.Sensors, reading)
	}

	for _, g := range c.groups {
		group := state.GroupReading{
			Name: g.Name, Classes: g.Classes, Aggregation: g.Aggregation,
			Enabled: g.Enabled, Members: g.SensorIDs,
		}
		if v, ok := summary[g.Name]; ok {
			group.Value, group.HasValue = v, true
		} else if v, ok := c.aggregate(g); ok {
			group.Value, group.HasValue = v, true
		}
		if group.HasValue {
			group.FanPct = curve.Interpolate(g.Curve, group.Value)
		}
		snap.Groups = append(snap.Groups, group)
	}
	return snap
}

func (c *Controller) publishes() bool {
	return c.statsd != nil || c.prometheus != nil || len(c.sinks) > 0 || c.store != nil || c.statusPath != ""
}

// writeStatus persists a JSON snapshot for headless inspection. It is
// throttled unless the mode changed, so a busy loop doesn't hammer the
// disk, and it is written atomically so a reader never sees a partial file.
func (c *Controller) writeStatus(snap state.Snapshot) {
	if c.statusPath == "" {
		return
	}
	if snap.Mode == c.lastStatusMode && time.Since(c.lastStatusWrite) < 10*time.Second {
		return
	}
	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		c.log.Warn("could not encode status snapshot", "error", err)
		return
	}
	dir := filepath.Dir(c.statusPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.log.Warn("could not create status directory", "error", err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".status-*.json")
	if err != nil {
		c.log.Warn("could not create status file", "error", err)
		return
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		c.log.Warn("could not write status file", "error", err)
		return
	}
	tmp.Chmod(0o644)
	if err := tmp.Close(); err != nil {
		c.log.Warn("could not close status file", "error", err)
		return
	}
	if err := os.Rename(name, c.statusPath); err != nil {
		c.log.Warn("could not replace status file", "error", err)
		return
	}
	c.lastStatusWrite = time.Now()
	c.lastStatusMode = snap.Mode
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }
