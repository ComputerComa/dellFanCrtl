// Package app wires the daemon together: policy file, approved inventory,
// hardware probing, the control loop's safety gate, reporting sinks and the
// web UI. Everything shares one discovered sensor model and one state
// snapshot.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"dellfanctl/internal/control"
	"dellfanctl/internal/discover"
	"dellfanctl/internal/inventory"
	"dellfanctl/internal/model"
	"dellfanctl/internal/reporting"
	"dellfanctl/internal/state"
	"dellfanctl/internal/webui"
)

// Options configures a daemon run.
type Options struct {
	ConfigPath string
	DryRun     bool
	// NoAutoMigrate disables adopting a legacy `sensors:` block as the
	// approved inventory on startup.
	NoAutoMigrate bool
	Log           *slog.Logger
}

// App owns the runtime.
type App struct {
	cfgPath    string
	invPath    string
	statusPath string
	dryRun     bool
	noAutoMig  bool
	log        *slog.Logger
	host       string

	mu    sync.Mutex // guards cfg, sinks, web
	cfg   *model.Config
	sinks []reporting.Sink
	web   *webui.Server

	gateMu    sync.Mutex // serializes probes/approvals
	store     *state.Store
	ctrl      *control.Controller
	candidate *inventory.Inventory
	report    discover.ProbeReport
	gate      state.GateStatus
}

// New loads the policy file and resolves derived paths. It does not probe
// hardware and does not start anything.
//
// The inventory path is resolved once, here: changing inventory.path in a
// running daemon takes effect on restart, so an approval can never be
// written to a different file than the one the gate is reading.
func New(opts Options) (*App, error) {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	cfg, err := model.Load(opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	return &App{
		cfgPath:    opts.ConfigPath,
		invPath:    cfg.InventoryPath(opts.ConfigPath),
		statusPath: cfg.StatusFilePath(opts.ConfigPath),
		dryRun:     opts.DryRun,
		noAutoMig:  opts.NoAutoMigrate,
		log:        log,
		host:       host,
		cfg:        cfg,
		store:      state.NewStore(),
	}, nil
}

// Config returns the loaded policy.
func (a *App) Config() *model.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

// Run starts the daemon and blocks until ctx is canceled.
func (a *App) Run(ctx context.Context, once bool) error {
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()

	if cfg.LegacyMQTT {
		a.log.Warn("config key 'mqtt' is no longer used; safe to remove")
	}
	if err := a.autoMigrate(); err != nil {
		return err
	}

	a.mu.Lock()
	a.sinks = a.buildSinks(cfg)
	sinks := a.sinks
	a.mu.Unlock()

	ctrl := control.NewWithOptions(cfg, a.log, control.Options{
		DryRun:         a.dryRun,
		Gate:           a,
		VerifyInterval: time.Duration(cfg.Inventory.VerifyInterval),
		Store:          a.store,
		Sinks:          sinks,
		StatusPath:     a.statusPath,
		Host:           a.host,
	})
	a.ctrl = ctrl

	if cfg.WebUI.Enabled {
		server, err := webui.NewServer(a, cfg.WebUI, a.log)
		if err != nil {
			a.log.Warn("could not start web UI", "error", err)
		} else if err := server.Start(); err != nil {
			a.log.Warn("could not start web UI", "error", err)
		} else {
			a.mu.Lock()
			a.web = server
			a.mu.Unlock()
			defer server.Close()
		}
	}

	return ctrl.Run(ctx, once)
}

// Evaluate implements control.Gate: probe hardware, compare it against the
// approved inventory, and report whether manual fan control is allowed.
func (a *App) Evaluate(ctx context.Context) (state.GateStatus, error) {
	a.gateMu.Lock()
	defer a.gateMu.Unlock()
	return a.evaluate(ctx), nil
}

// Rescan is the web UI's "re-probe now".
func (a *App) Rescan(ctx context.Context) (state.GateStatus, error) {
	status, err := a.Evaluate(ctx)
	if a.ctrl != nil {
		a.ctrl.InvalidateGate()
	}
	return status, err
}

func (a *App) evaluate(ctx context.Context) state.GateStatus {
	cfg := a.Config()
	status := state.GateStatus{ProbedAt: time.Now(), InventoryPath: a.invPath}

	approved, err := inventory.Load(a.invPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		status.Pending = true
		status.Reason = fmt.Sprintf("no approved inventory at %s; run 'dellfanctl inventory approve'", a.invPath)
	case err != nil:
		status.Incomplete = true
		status.Reason = fmt.Sprintf("approved inventory is unreadable: %v", err)
	default:
		status.Approved = true
		status.ApprovedAt = approved.ApprovedAt
		status.ApprovedBy = approved.ApprovedBy
	}

	res, probeErr := a.probe(ctx, cfg)
	if probeErr != nil {
		status.Incomplete = true
		status.Reason = joinReason(status.Reason, fmt.Sprintf("discovery failed: %v", probeErr))
		a.gate = status
		return status
	}
	a.candidate = res.Inventory
	a.report = res.Report

	drift := inventory.Diff(approved, res.Inventory)
	drift.Incomplete = append(drift.Incomplete, res.Report.IncompleteReasons()...)
	added, missing, replaced, reclassified, changed := drift.Counts()
	status.Counts = state.DriftCounts{
		Added: added, Missing: missing, Replaced: replaced,
		Reclassified: reclassified, Changed: changed,
		Incomplete: len(drift.Incomplete),
	}
	status.Lines = drift.Lines()

	if len(res.Report.IncompleteReasons()) > 0 {
		status.Incomplete = true
	}
	if drift.HasChanges() {
		status.Pending = true
	}
	if status.Pending && status.Reason == "" {
		status.Reason = "hardware differs from the approved inventory"
	}
	if status.Incomplete && status.Reason == "" {
		status.Reason = "discovery is incomplete"
	}

	status.OK = status.Approved && !status.Pending && !status.Incomplete
	if status.OK {
		status.Sensors = approved.Sensors
	}
	a.gate = status
	return status
}

func (a *App) probe(ctx context.Context, cfg *model.Config) (*discover.Result, error) {
	probeCtx, cancel := context.WithTimeout(ctx, cfg.ProbeTimeoutOr(90*time.Second))
	defer cancel()
	return discover.Probe(probeCtx, discover.Options{
		IpmitoolPath: cfg.IpmitoolPath,
		SmartctlPath: cfg.SmartctlPath,
		SkipIPMI:     cfg.Inventory.SkipIPMI,
		SkipSMART:    cfg.Inventory.SkipSMART,
		Logf:         func(format string, args ...interface{}) { a.log.Debug(fmt.Sprintf(format, args...)) },
	})
}

// Approve re-probes hardware and adopts the result as the approved
// inventory. Policy - curves, thresholds, groups, reporting - is never
// modified by an approval.
func (a *App) Approve(ctx context.Context, by string) (inventory.ApprovalReport, error) {
	// The probe lock is released before touching the controller: a tick
	// holds the controller lock while it calls Evaluate, so taking them in
	// the opposite order here would deadlock.
	a.gateMu.Lock()

	var rep inventory.ApprovalReport
	approved, err := inventory.Load(a.invPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		a.gateMu.Unlock()
		return rep, err
	}
	res, err := a.probe(ctx, a.Config())
	if err != nil {
		a.gateMu.Unlock()
		return rep, err
	}
	next, rep := inventory.Approve(approved, res.Inventory, time.Now(), by, a.host)
	if err := inventory.Save(a.invPath, next); err != nil {
		a.gateMu.Unlock()
		return rep, err
	}
	a.candidate = res.Inventory
	a.report = res.Report
	a.gateMu.Unlock()

	a.log.Info("inventory approved", "by", by, "sensors", len(next.Sensors), "path", a.invPath)
	if a.ctrl != nil {
		a.ctrl.InvalidateGate()
	}
	return rep, nil
}

// autoMigrate adopts a legacy `sensors:` block as the approved inventory so
// an upgraded install keeps working. This is not "silently accepting a
// hardware change": it adopts exactly the sensor list the operator already
// reviewed when they wrote that config, and the gate still refuses manual
// control if live hardware differs from it.
func (a *App) autoMigrate() error {
	cfg := a.Config()
	if !cfg.LegacySensors {
		return nil
	}
	if inventory.Exists(a.invPath) {
		a.log.Warn("policy file still embeds a legacy 'sensors:' list; the approved inventory takes precedence",
			"inventory", a.invPath, "hint", "run 'dellfanctl migrate' to clean up the policy file")
		return nil
	}
	if a.noAutoMig {
		a.log.Warn("legacy 'sensors:' list found but auto-migration is disabled; fan control stays blocked until an inventory is approved",
			"hint", "run 'dellfanctl migrate' or 'dellfanctl inventory approve'")
		return nil
	}
	if a.dryRun {
		a.log.Warn("[dry-run] would adopt the legacy 'sensors:' list as the approved inventory",
			"sensors", len(cfg.Sensors), "path", a.invPath)
		return nil
	}
	inv := inventory.FromConfig(cfg, "migrate", a.host)
	if err := inventory.Save(a.invPath, inv); err != nil {
		return fmt.Errorf("migrating legacy sensors to %s: %w", a.invPath, err)
	}
	a.log.Warn("adopted the legacy 'sensors:' list from the policy file as the approved inventory",
		"sensors", len(inv.Sensors), "path", a.invPath,
		"note", "live hardware is still verified against it; run 'dellfanctl migrate' to clean up the policy file")
	return nil
}

func (a *App) buildSinks(cfg *model.Config) []reporting.Sink {
	var sinks []reporting.Sink
	if cfg.MQTT.Enabled {
		sinks = append(sinks, reporting.NewMQTTSink(cfg.MQTT, a.host, a.log))
	}
	if cfg.Zabbix.Enabled {
		sinks = append(sinks, reporting.NewZabbixSink(cfg.Zabbix, a.log))
	}
	return sinks
}

// --- webui.Backend ---

// Snapshot returns the latest control-loop snapshot.
func (a *App) Snapshot() (state.Snapshot, bool) { return a.store.Latest() }

// Policy returns the current policy.
func (a *App) Policy() *model.Config { return a.Config() }

// PolicyPath returns the policy file path.
func (a *App) PolicyPath() string { return a.cfgPath }

// InventoryPath returns the approved inventory path.
func (a *App) InventoryPath() string { return a.invPath }

// Approved returns the approved inventory, or nil when none exists.
func (a *App) Approved() (*inventory.Inventory, error) {
	inv, err := inventory.Load(a.invPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return inv, nil
}

// Gate returns the last gate evaluation.
func (a *App) Gate() state.GateStatus {
	a.gateMu.Lock()
	defer a.gateMu.Unlock()
	return a.gate
}

// SavePolicy validates and atomically writes a new policy, then applies it
// to the running controller and reporting sinks.
func (a *App) SavePolicy(cfg *model.Config) error {
	if cfg == nil {
		return errors.New("no policy supplied")
	}
	cfg.Version = 2
	// The inventory is the record of what exists; drop the legacy embedded
	// sensor list once there is one to take over from it.
	if inventory.Exists(a.invPath) {
		cfg.Sensors = nil
		cfg.LegacySensors = false
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("policy rejected: %w", err)
	}
	if err := model.SaveAtomic(a.cfgPath, cfg); err != nil {
		return err
	}

	a.mu.Lock()
	a.cfg = cfg
	oldSinks := a.sinks
	a.sinks = a.buildSinks(cfg)
	newSinks := a.sinks
	a.mu.Unlock()

	if a.ctrl != nil {
		if err := a.ctrl.Reconfigure(cfg); err != nil {
			return err
		}
		a.ctrl.SetStatusPath(cfg.StatusFilePath(a.cfgPath))
		a.ctrl.SetSinks(newSinks)
		a.ctrl.InvalidateGate()
	}
	for _, sink := range oldSinks {
		if err := sink.Close(); err != nil {
			a.log.Warn("closing replaced sink failed", "sink", sink.Name(), "error", err)
		}
	}
	a.log.Info("policy saved", "path", a.cfgPath)
	return nil
}

func joinReason(existing, addition string) string {
	if existing == "" {
		return addition
	}
	return existing + "; " + addition
}
