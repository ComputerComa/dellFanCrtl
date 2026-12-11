package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"dellfanctl/internal/discover"
	"dellfanctl/internal/inventory"
	"dellfanctl/internal/model"
)

// cmdMigrate converts a pre-v2 config (sensors, per-sensor thresholds and
// explicit group membership baked into one file) into the v2 split: policy
// in config.yaml, hardware in the approved inventory.
//
// It is deliberately explicit rather than automatic: the policy file is
// rewritten (YAML round-trip, so comments are lost) and a timestamped
// backup is kept. Nothing about the running daemon changes until it is
// restarted.
func cmdMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath, "path to the policy config file")
	inventoryPath := fs.String("inventory", "", "approved inventory path (default: from policy, else next to it)")
	skipProbe := fs.Bool("skip-probe", false, "do not probe hardware; keep every legacy per-sensor value as an explicit override")
	yes := fs.Bool("yes", false, "required: confirm rewriting the policy file")
	fs.Parse(args)

	cfg, err := model.Load(*configPath)
	if err != nil {
		return fmt.Errorf("reading policy (nothing to migrate): %w", err)
	}
	invPath := *inventoryPath
	if invPath == "" {
		invPath = cfg.InventoryPath(*configPath)
	}

	if !cfg.LegacySensors && inventory.Exists(invPath) {
		fmt.Printf("Nothing to do: %s has no embedded 'sensors:' list and %s already exists.\n", *configPath, invPath)
		return nil
	}
	if !*yes {
		fmt.Printf("This will rewrite %s (a timestamped backup is kept) and write %s.\n", *configPath, invPath)
		return fmt.Errorf("re-run with --yes to confirm")
	}

	legacy := cfg.Sensors
	host, _ := os.Hostname()

	var notes []string
	invExisted := inventory.Exists(invPath)
	if invExisted {
		notes = append(notes, fmt.Sprintf("kept the existing approved inventory at %s (not overwritten)", invPath))
	} else {
		inv := inventory.FromConfig(cfg, "migrate", host)
		if err := inventory.Save(invPath, inv); err != nil {
			return err
		}
		notes = append(notes, fmt.Sprintf("adopted %d legacy sensor(s) as the approved inventory at %s", len(inv.Sensors), invPath))
	}

	candidate := map[string]model.Sensor{}
	if !*skipProbe {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		opts := discover.Options{
			IpmitoolPath: cfg.IpmitoolPath,
			SmartctlPath: cfg.SmartctlPath,
			SkipIPMI:     cfg.Inventory.SkipIPMI,
			SkipSMART:    cfg.Inventory.SkipSMART,
		}
		if res, err := discover.Probe(ctx, opts); err == nil {
			candidate = res.Inventory.ByIdentity()
			notes = append(notes, "probed hardware to keep the override list sparse")
		} else {
			notes = append(notes, fmt.Sprintf("probe failed (%v); keeping every legacy per-sensor value as an explicit override", err))
		}
	} else {
		notes = append(notes, "probe skipped; keeping every legacy per-sensor value as an explicit override")
	}

	groups, groupNotes := convertGroups(cfg.Groups, legacy)
	notes = append(notes, groupNotes...)

	overrides, overrideNotes := buildOverrides(legacy, candidate, groups)
	notes = append(notes, overrideNotes...)

	next := *cfg
	next.Version = 2
	next.Sensors = nil
	next.LegacySensors = false
	next.Groups = groups
	next.SensorOverrides = overrides
	if err := next.Validate(); err != nil {
		return fmt.Errorf("migrated policy is invalid (nothing was written): %w", err)
	}

	backup := fmt.Sprintf("%s.bak-%s", *configPath, time.Now().Format("20060102-150405"))
	original, err := os.ReadFile(*configPath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(backup, original, 0o600); err != nil {
		return fmt.Errorf("writing backup: %w", err)
	}
	if err := model.SaveAtomic(*configPath, &next); err != nil {
		return err
	}

	fmt.Printf("Migrated %s -> v2 policy + approved inventory.\n\n", *configPath)
	fmt.Printf("  backup:    %s\n", backup)
	fmt.Printf("  inventory: %s\n", invPath)
	fmt.Printf("  groups:    %d\n", len(groups))
	fmt.Printf("  overrides: %d per-sensor exception(s)\n\n", len(overrides))
	for _, note := range notes {
		fmt.Println("  - " + note)
	}
	fmt.Println("\nReview both files, then:")
	fmt.Printf("  dellfanctl inventory status --config %s\n", *configPath)
	fmt.Printf("  dellfanctl run --config %s --dry-run\n", *configPath)
	return nil
}

// convertGroups rewrites groups whose membership was an explicit id list
// into class selectors when every referenced sensor shares one class - the
// point of the migration being that membership follows discovery from now
// on. Mixed or unresolvable groups keep their explicit ids.
func convertGroups(groups []model.Group, sensors []model.Sensor) ([]model.Group, []string) {
	byID := make(map[string]model.Sensor, len(sensors))
	for _, s := range sensors {
		byID[s.ID] = s
	}
	var notes []string
	out := make([]model.Group, 0, len(groups))
	for _, g := range groups {
		next := g
		if len(g.Classes) == 0 && g.Match == "" && len(g.SensorIDs) > 0 {
			classes := map[model.SensorClass]bool{}
			known := true
			for _, id := range g.SensorIDs {
				s, ok := byID[id]
				if !ok {
					known = false
					break
				}
				classes[s.Class] = true
			}
			if known && len(classes) == 1 {
				for class := range classes {
					next.Classes = []model.SensorClass{class}
				}
				next.SensorIDs = nil
				notes = append(notes, fmt.Sprintf("group %q now selects class %q instead of %d explicit sensor id(s)",
					g.Name, next.Classes[0], len(g.SensorIDs)))
			} else {
				notes = append(notes, fmt.Sprintf("group %q keeps its explicit sensor_ids (mixed classes or unknown sensors)", g.Name))
			}
		}
		out = append(out, next)
	}
	return out, notes
}

// buildOverrides preserves operator intent that used to live on individual
// sensors: thresholds, min RPM, disabled flags and required pins. Only
// values that differ from what discovery would produce become overrides, so
// the policy stays sparse and group/class-oriented.
func buildOverrides(legacy []model.Sensor, candidate map[string]model.Sensor, groups []model.Group) ([]model.SensorOverride, []string) {
	derived := make([]model.Sensor, len(legacy))
	copy(derived, legacy)
	resolved, _ := model.ResolveGroups(groups, derived)
	model.MarkRequired(derived, resolved, nil)
	derivedRequired := make(map[string]bool, len(derived))
	for _, s := range derived {
		derivedRequired[s.ID] = s.Required
	}

	var overrides []model.SensorOverride
	var notes []string
	for _, s := range legacy {
		cand, hasCand := candidate[s.Identity()]
		override := model.SensorOverride{Sensor: s.ID}
		used := false

		if s.WarnC != 0 && (!hasCand || cand.WarnC != s.WarnC) {
			value := s.WarnC
			override.WarnC = &value
			used = true
		}
		if s.CritC != 0 && (!hasCand || cand.CritC != s.CritC) {
			value := s.CritC
			override.CritC = &value
			used = true
		}
		if s.MinRPM != 0 && (!hasCand || cand.MinRPM != s.MinRPM) {
			value := s.MinRPM
			override.MinRPM = &value
			used = true
		}
		if s.Disabled && (!hasCand || !cand.Disabled) {
			value := true
			override.Disabled = &value
			used = true
		}
		if s.Required != derivedRequired[s.ID] {
			value := s.Required
			override.Required = &value
			used = true
		}
		if used {
			overrides = append(overrides, override)
		}
	}
	if len(overrides) > 0 {
		notes = append(notes, fmt.Sprintf("%d sensor(s) keep hand-tuned thresholds/flags as sensor_overrides", len(overrides)))
	} else {
		notes = append(notes, "no per-sensor overrides were needed")
	}
	sort.Slice(overrides, func(i, j int) bool { return overrides[i].Sensor < overrides[j].Sensor })
	return overrides, notes
}

// cmdStatus prints the status snapshot the running daemon writes, so a
// headless install can be inspected without the web UI.
func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath, "path to the policy config file")
	statusPath := fs.String("status-path", "", "status snapshot path (default: from policy)")
	asJSON := fs.Bool("json", false, "print the raw JSON snapshot")
	fs.Parse(args)

	path := *statusPath
	if path == "" {
		cfg, err := model.Load(*configPath)
		if err != nil {
			return fmt.Errorf("reading policy (pass --status-path to skip): %w", err)
		}
		path = cfg.StatusFilePath(*configPath)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no status snapshot at %s (is the daemon running?)", path)
		}
		return err
	}
	if *asJSON {
		fmt.Println(string(body))
		return nil
	}
	return printStatus(body)
}
