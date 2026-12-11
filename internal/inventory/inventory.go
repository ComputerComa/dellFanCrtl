// Package inventory holds the operator-approved hardware inventory: the
// record of which sensors exist, where they are read from, and what
// hardware they turned out to be.
//
// It is deliberately a separate file from the control policy
// (internal/model.Config). Policy says how to drive fans; the inventory
// says what is physically there. Keeping them apart is what makes the
// safety property this project needs possible: a hardware change shows up
// as drift against an approved record, instead of being silently absorbed
// into a regenerated config.
//
// Nothing here ever touches hardware. Discovery produces a *candidate*
// inventory; only an explicit operator approval (Approve) turns a candidate
// into the approved record.
package inventory

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"dellfanctl/internal/model"
	"gopkg.in/yaml.v3"
)

// Version is the on-disk inventory schema version.
const Version = 1

// Inventory is the approved set of sensors.
type Inventory struct {
	Version    int            `yaml:"version"`
	ApprovedAt time.Time      `yaml:"approved_at"`
	ApprovedBy string         `yaml:"approved_by,omitempty"`
	Source     string         `yaml:"source,omitempty"`
	Host       string         `yaml:"host,omitempty"`
	Sensors    []model.Sensor `yaml:"sensors"`
}

// New builds an unapproved inventory from freshly discovered sensors.
// ApprovedAt stays zero until an operator approves it.
func New(sensors []model.Sensor, source string) *Inventory {
	out := make([]model.Sensor, len(sensors))
	copy(out, sensors)
	return &Inventory{Version: Version, Source: source, Sensors: out}
}

// FromConfig builds an inventory out of a pre-v2 config file's embedded
// sensor list. Used by migration: the sensors in an existing config were
// reviewed by a human when that config was written, so adopting them as
// the approved inventory preserves exactly what was already trusted -
// no more, no less.
func FromConfig(cfg *model.Config, source, host string) *Inventory {
	inv := New(cfg.Sensors, source)
	inv.Host = host
	inv.ApprovedAt = time.Now().UTC()
	if cfg.Version > 0 {
		inv.ApprovedBy = fmt.Sprintf("migrated from config.yaml (version %d)", cfg.Version)
	}
	return inv
}

// Exists reports whether an approved inventory file is present.
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Load reads the approved inventory. A missing file is reported as an
// error wrapping os.ErrNotExist so callers can treat "not approved yet"
// differently from "unreadable".
func Load(path string) (*Inventory, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading approved inventory %s: %w", path, err)
	}
	var inv Inventory
	if err := yaml.Unmarshal(b, &inv); err != nil {
		return nil, fmt.Errorf("parsing approved inventory %s: %w", path, err)
	}
	if inv.Version == 0 {
		inv.Version = Version
	}
	return &inv, nil
}

// Save writes inv atomically (temp file + rename) with owner-only
// permissions, so a crash mid-write can never leave a half-written
// inventory that would read as "approved".
func Save(path string, inv *Inventory) error {
	if inv.Version == 0 {
		inv.Version = Version
	}
	b, err := yaml.Marshal(inv)
	if err != nil {
		return fmt.Errorf("encoding inventory: %w", err)
	}
	out := append([]byte(inventoryHeader), b...)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating inventory directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".inventory-*.yaml")
	if err != nil {
		return fmt.Errorf("creating temp inventory file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return fmt.Errorf("writing inventory: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("setting inventory permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing inventory: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replacing inventory %s: %w", path, err)
	}
	return nil
}

// ByIdentity indexes sensors by their stable identity key.
func (i *Inventory) ByIdentity() map[string]model.Sensor {
	if i == nil {
		return nil
	}
	out := make(map[string]model.Sensor, len(i.Sensors))
	for _, s := range i.Sensors {
		out[s.Identity()] = s
	}
	return out
}

// SensorByID returns the sensor with the given id, or nil.
func (i *Inventory) SensorByID(id string) *model.Sensor {
	if i == nil {
		return nil
	}
	for idx := range i.Sensors {
		if i.Sensors[idx].ID == id {
			return &i.Sensors[idx]
		}
	}
	return nil
}

// Change is one sensor whose attributes differ between the approved
// inventory and a fresh probe.
type Change struct {
	Before model.Sensor
	After  model.Sensor
	Fields []string
}

// Drift is the full comparison between an approved inventory and a freshly
// probed candidate. Every non-empty category requires operator approval
// before manual fan control may resume.
type Drift struct {
	// Added: found by the probe, never approved.
	Added []model.Sensor
	// Missing: approved, but the probe could not confirm them. A required
	// one going stale is what used to trip the safety fallback.
	Missing []model.Sensor
	// Replaced: same physical slot/address, different hardware - e.g. a
	// drive swapped into the same bay with a new model or serial.
	Replaced []Change
	// Reclassified: same sensor, different class (classification rules or
	// board entities changed), which changes which group it feeds.
	Reclassified []Change
	// Changed: same sensor, same class, different descriptive or
	// hardware-reported attributes (name, BMC thresholds, entity).
	Changed []Change
	// Incomplete lists probe-level failures ("smartctl scan failed"), as
	// opposed to per-sensor differences.
	Incomplete []string
}

// HasChanges reports whether any per-sensor difference exists.
func (d Drift) HasChanges() bool {
	return len(d.Added) > 0 || len(d.Missing) > 0 || len(d.Replaced) > 0 ||
		len(d.Reclassified) > 0 || len(d.Changed) > 0
}

// RequiresApproval reports whether manual fan control must stay blocked.
func (d Drift) RequiresApproval() bool {
	return d.HasChanges() || len(d.Incomplete) > 0
}

// Counts returns the per-category counts, for metrics and status output.
func (d Drift) Counts() (added, missing, replaced, reclassified, changed int) {
	return len(d.Added), len(d.Missing), len(d.Replaced), len(d.Reclassified), len(d.Changed)
}

// Diff compares an approved inventory against a freshly probed candidate.
// Neither input is modified. approved may be nil, which reports every
// candidate sensor as added.
func Diff(approved, candidate *Inventory) Drift {
	var d Drift
	approvedByKey := approved.ByIdentity()
	candidateByKey := candidate.ByIdentity()

	for _, s := range sensorsOf(approved) {
		if _, ok := candidateByKey[s.Identity()]; !ok {
			d.Missing = append(d.Missing, s)
		}
	}
	for _, s := range candidate.Sensors {
		before, ok := approvedByKey[s.Identity()]
		if !ok {
			d.Added = append(d.Added, s)
			continue
		}
		if fields := replacementFields(before, s); len(fields) > 0 {
			d.Replaced = append(d.Replaced, Change{Before: before, After: s, Fields: fields})
		}
		if before.Class != s.Class {
			d.Reclassified = append(d.Reclassified, Change{
				Before: before, After: s,
				Fields: []string{fmt.Sprintf("class %s -> %s", before.Class, s.Class)},
			})
		}
		if fields := attributeFields(before, s); len(fields) > 0 {
			d.Changed = append(d.Changed, Change{Before: before, After: s, Fields: fields})
		}
	}

	sortSensors(d.Added)
	sortSensors(d.Missing)
	sortChanges(d.Replaced)
	sortChanges(d.Reclassified)
	sortChanges(d.Changed)
	sort.Strings(d.Incomplete)
	return d
}

func replacementFields(before, after model.Sensor) []string {
	var fields []string
	if before.Model != after.Model {
		fields = append(fields, fmt.Sprintf("model %q -> %q", before.Model, after.Model))
	}
	if before.Serial != after.Serial {
		fields = append(fields, fmt.Sprintf("serial %q -> %q", before.Serial, after.Serial))
	}
	return fields
}

func attributeFields(before, after model.Sensor) []string {
	var fields []string
	if before.Name != after.Name {
		fields = append(fields, fmt.Sprintf("name %q -> %q", before.Name, after.Name))
	}
	if before.Entity != after.Entity {
		fields = append(fields, fmt.Sprintf("entity %q -> %q", before.Entity, after.Entity))
	}
	if before.WarnC != after.WarnC {
		fields = append(fields, fmt.Sprintf("warn_c %v -> %v", before.WarnC, after.WarnC))
	}
	if before.CritC != after.CritC {
		fields = append(fields, fmt.Sprintf("crit_c %v -> %v", before.CritC, after.CritC))
	}
	if before.MinRPM != after.MinRPM {
		fields = append(fields, fmt.Sprintf("min_rpm %v -> %v", before.MinRPM, after.MinRPM))
	}
	return fields
}

func sensorsOf(inv *Inventory) []model.Sensor {
	if inv == nil {
		return nil
	}
	return inv.Sensors
}

func sortSensors(s []model.Sensor) {
	sort.Slice(s, func(i, j int) bool {
		if s[i].Identity() != s[j].Identity() {
			return s[i].Identity() < s[j].Identity()
		}
		return s[i].ID < s[j].ID
	})
}

func sortChanges(c []Change) {
	sort.Slice(c, func(i, j int) bool { return c[i].After.Identity() < c[j].After.Identity() })
}

// Lines renders the drift as human-readable lines, one per finding, for
// logs, the CLI and the web UI.
func (d Drift) Lines() []string {
	var lines []string
	for _, reason := range d.Incomplete {
		lines = append(lines, fmt.Sprintf("! incomplete   %s", reason))
	}
	for _, s := range d.Missing {
		req := ""
		if s.Required {
			req = " (required)"
		}
		lines = append(lines, fmt.Sprintf("- missing      %s [%s]%s", describe(s), s.Identity(), req))
	}
	for _, s := range d.Added {
		lines = append(lines, fmt.Sprintf("+ added        %s [%s] class=%s", describe(s), s.Identity(), s.Class))
	}
	for _, c := range d.Replaced {
		lines = append(lines, fmt.Sprintf("~ replaced     %s [%s] %s", describe(c.After), c.After.Identity(), strings.Join(c.Fields, ", ")))
	}
	for _, c := range d.Reclassified {
		lines = append(lines, fmt.Sprintf("! reclassified %s [%s] %s", describe(c.After), c.After.Identity(), strings.Join(c.Fields, ", ")))
	}
	for _, c := range d.Changed {
		lines = append(lines, fmt.Sprintf("~ changed      %s [%s] %s", describe(c.After), c.After.Identity(), strings.Join(c.Fields, ", ")))
	}
	return lines
}

func describe(s model.Sensor) string {
	name := s.Name
	if name == "" {
		name = s.ID
	}
	return fmt.Sprintf("%s (%s)", name, s.Address())
}

// ApprovalReport summarizes what an approval adopted.
type ApprovalReport struct {
	At           time.Time
	By           string
	Kept         int
	Added        int
	Removed      int
	Replaced     int
	Reclassified int
	Changed      int
	AddedIDs     []string
	RemovedIDs   []string
}

// String renders the report for the CLI/web UI.
func (r ApprovalReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "approved %d sensor(s): %d unchanged, %d added, %d removed, %d replaced, %d reclassified, %d changed",
		r.Kept+r.Added, r.Kept, r.Added, r.Removed, r.Replaced, r.Reclassified, r.Changed)
	return b.String()
}

// Approve adopts candidate as the new approved inventory. Sensor IDs are
// preserved for sensors that already existed (so policy references and
// per-sensor overrides keep pointing at the same thing); new sensors get
// their candidate ID, uniquified if it would collide. Policy is never
// touched - approving hardware must not disturb tuned curves.
//
// approved may be nil (first approval).
func Approve(approved, candidate *Inventory, now time.Time, by, host string) (*Inventory, ApprovalReport) {
	drift := Diff(approved, candidate)
	rep := ApprovalReport{At: now, By: by}
	added, missing, replaced, reclassified, changed := drift.Counts()
	rep.Added, rep.Removed, rep.Replaced, rep.Reclassified, rep.Changed = added, missing, replaced, reclassified, changed
	for _, s := range drift.Missing {
		rep.RemovedIDs = append(rep.RemovedIDs, s.ID)
	}

	approvedByKey := approved.ByIdentity()
	out := &Inventory{
		Version:    Version,
		ApprovedAt: now.UTC(),
		ApprovedBy: by,
		Source:     "probe",
		Host:       host,
	}

	usedIDs := make(map[string]bool, len(candidate.Sensors))
	for _, cs := range candidate.Sensors {
		s := cs
		if before, ok := approvedByKey[s.Identity()]; ok {
			s.ID = before.ID
			// Required is policy-derived at runtime; keep whatever the
			// approved record said so an explicit pin survives.
			s.Required = before.Required
			rep.Kept++
		} else {
			s.ID = uniqueID(usedIDs, s.ID)
			rep.AddedIDs = append(rep.AddedIDs, s.ID)
		}
		usedIDs[s.ID] = true
		out.Sensors = append(out.Sensors, s)
	}
	return out, rep
}

func uniqueID(used map[string]bool, id string) string {
	if id == "" {
		id = "sensor"
	}
	candidate := id
	for n := 2; used[candidate]; n++ {
		candidate = fmt.Sprintf("%s-%d", id, n)
	}
	return candidate
}

const inventoryHeader = `# dellfanctl approved hardware inventory.
#
# This file records what hardware an operator has explicitly approved for
# fan control. It is NOT generated automatically: 'dellfanctl inventory
# approve' (or the web UI) is the only thing that rewrites it.
#
# The daemon compares live hardware against this file and refuses to enter
# manual fan control while they differ, keeping the iDRAC in automatic
# mode. Review a pending change with:
#   dellfanctl inventory status
#
# Control policy (curves, thresholds, reporting) lives in config.yaml.

`
