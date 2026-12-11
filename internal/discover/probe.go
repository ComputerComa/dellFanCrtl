package discover

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"dellfanctl/internal/classify"
	"dellfanctl/internal/inventory"
	"dellfanctl/internal/ipmi"
	"dellfanctl/internal/model"
	"dellfanctl/internal/smart"
)

// ProbeReport records how complete a hardware probe was. A probe that
// found sensors can still be incomplete (a disk answered but didn't report
// a temperature, smartctl couldn't be reached at all, ...), and an
// incomplete probe must never be mistaken for "hardware changed" - the
// control gate keeps the iDRAC in automatic mode in both cases, but tells
// the operator which one happened.
type ProbeReport struct {
	IPMIAttempted  bool
	SMARTAttempted bool
	IPMIErr        error
	SMARTErr       error
	IPMICount      int
	DiskCount      int
	// Unreadable lists devices that were found but could not be read or
	// reported no temperature.
	Unreadable []string
	Warnings   []string
}

// IncompleteReasons returns one human-readable line per reason the probe
// cannot be trusted as a full picture of the hardware.
func (r ProbeReport) IncompleteReasons() []string {
	var out []string
	if r.IPMIErr != nil {
		out = append(out, fmt.Sprintf("ipmi probe failed: %v", r.IPMIErr))
	}
	if r.SMARTErr != nil {
		out = append(out, fmt.Sprintf("smartctl scan failed: %v", r.SMARTErr))
	}
	out = append(out, r.Unreadable...)
	sort.Strings(out)
	return out
}

// Complete reports whether the probe saw everything it set out to see.
func (r ProbeReport) Complete() bool { return len(r.IncompleteReasons()) == 0 }

// Result is a probe: a candidate (unapproved) inventory plus how it went.
type Result struct {
	Inventory *inventory.Inventory
	Report    ProbeReport
}

// Probe reads hardware and returns an unapproved candidate inventory.
// It only reads hardware state; it never issues fan-control commands.
func Probe(ctx context.Context, opts Options) (*Result, error) {
	sensors, rep, err := probeSensors(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &Result{Inventory: inventory.New(sensors, "probe"), Report: rep}, nil
}

// probeSensors is the single implementation of "read every sensor we care
// about". Run (the legacy config-generating path) and Probe (the inventory
// path) both go through it, so the two can never disagree about what
// exists.
func probeSensors(ctx context.Context, opts Options) ([]model.Sensor, ProbeReport, error) {
	cfg := model.Default()
	if opts.IpmitoolPath != "" {
		cfg.IpmitoolPath = opts.IpmitoolPath
	}
	if opts.SmartctlPath != "" {
		cfg.SmartctlPath = opts.SmartctlPath
	}
	usedIDs := map[string]bool{}
	cpuOccurrence := 0
	var rep ProbeReport
	var sensors []model.Sensor

	if !opts.SkipIPMI {
		rep.IPMIAttempted = true
		rows, err := ipmi.ListSensors(ctx, cfg.IpmitoolPath)
		if err != nil {
			// Recorded rather than fatal: a machine whose BMC is briefly
			// unreachable still has disks we can describe, and the gate
			// needs to say "incomplete", not "hardware changed".
			rep.IPMIErr = err
			opts.log("warning: ipmi sensor probe failed: %v", err)
		} else {
			entities, err := ipmi.ListEntities(ctx, cfg.IpmitoolPath)
			if err != nil {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("could not read sensor entities (%v); generic sensor names may be ambiguous", err))
				opts.log("warning: could not read sensor entities (%v); generic sensor names may be ambiguous", err)
			} else {
				ipmi.MergeEntities(rows, entities)
			}

			nameOccurrence := map[string]int{}
			for _, s := range rows {
				// Counted over every row regardless of what's kept below, so
				// this occurrence index matches what the runtime control loop
				// computes the same way over its own (unfiltered) sensor list
				// call each tick - needed because some boards (including the
				// one this was developed against) report multiple sensors
				// under the exact same name, e.g. two sensors both literally
				// named "Temp" for CPU1/CPU2.
				nameOccurrence[s.Name]++
				occurrence := nameOccurrence[s.Name]

				if !s.HasReading {
					continue
				}
				unit := strings.ToLower(s.Unit)
				if !strings.Contains(unit, "degrees") && !strings.Contains(unit, "rpm") {
					// Skip non-temp/fan analog sensors (usage %, voltage,
					// current, power draw) for now: they add noise to a
					// fan-control config without being obviously actionable.
					continue
				}
				class := classify.IPMISensor(s.Name, s.Unit, s.Entity)
				if class == model.ClassCPU {
					cpuOccurrence++
				}
				display := classify.DisplayName(s.Name, class, cpuOccurrence)
				id := uniqueID(usedIDs, "ipmi-"+display)

				sensor := model.Sensor{
					ID:         id,
					Name:       display,
					Class:      class,
					Source:     model.SourceIPMI,
					IPMIName:   s.Name,
					Occurrence: occurrence,
					Entity:     s.Entity,
				}
				switch class {
				case model.ClassFanRPM:
					min := s.Reading * 0.3
					if min < 300 {
						min = 300
					}
					sensor.MinRPM = round1(min)
				case model.ClassCPU, model.ClassInlet, model.ClassExhaust, model.ClassBoard:
					if s.HasUNC {
						sensor.WarnC = s.UNC
					}
					if s.HasUCR {
						sensor.CritC = s.UCR
					}
				}
				sensors = append(sensors, sensor)
				opts.log("ipmi sensor: %-20s class=%-6s reading=%.1f%s", display, class, s.Reading, unitSuffix(s.Unit))
			}
			rep.IPMICount = len(sensors)
		}
	}

	if !opts.SkipSMART {
		rep.SMARTAttempted = true
		devices, err := smart.Scan(ctx, cfg.SmartctlPath)
		if err != nil {
			rep.SMARTErr = err
			opts.log("warning: smartctl scan failed (%v); skipping disk discovery", err)
		} else {
			diskNum := 0
			for _, d := range devices {
				info, err := smart.ReadInfo(ctx, cfg.SmartctlPath, d.Name, d.Type)
				if err != nil {
					// The slot is occupied but unreadable: that is an
					// incomplete probe, not a removed drive.
					rep.Unreadable = append(rep.Unreadable, fmt.Sprintf("disk %s (-d %s) could not be read: %v", d.Name, d.Type, err))
					opts.log("warning: could not read %s (-d %s): %v", d.Name, d.Type, err)
					continue
				}
				if !info.HasTemp {
					rep.Unreadable = append(rep.Unreadable, fmt.Sprintf("disk %s (-d %s) reported no temperature", d.Name, d.Type))
					opts.log("skipping %s (-d %s): no temperature reported", d.Name, d.Type)
					continue
				}
				diskNum++
				label := info.Model
				if label == "" {
					label = d.Type
				}
				display := fmt.Sprintf("Disk %d Temp (%s)", diskNum, label)
				id := uniqueID(usedIDs, fmt.Sprintf("smart-disk-%d", diskNum))
				sensors = append(sensors, model.Sensor{
					ID:         id,
					Name:       display,
					Class:      model.ClassDisk,
					Source:     model.SourceSMART,
					Device:     d.Name,
					DeviceType: d.Type,
					// Model and serial are what make a same-bay drive swap
					// detectable (see inventory.Diff).
					Model:  info.Model,
					Serial: info.Serial,
					WarnC:  50,
					CritC:  60,
				})
				opts.log("smart disk: %-30s serial=%-20s reading=%.1fC", display, info.Serial, info.TempC)
			}
			rep.DiskCount = diskNum
		}
	}

	if len(sensors) == 0 {
		return nil, rep, fmt.Errorf("no sensors discovered (ipmitool/smartctl unavailable or produced no usable data)")
	}
	return sensors, rep, nil
}
