package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"dellfanctl/internal/discover"
	"dellfanctl/internal/inventory"
	"dellfanctl/internal/model"
)

// exitDrift is returned by drift-reporting commands so cron/monitoring can
// tell "approval pending" apart from "the probe failed".
const exitDrift = 2

type probeFlags struct {
	configPath   *string
	ipmitoolPath *string
	smartctlPath *string
	skipIPMI     *bool
	skipSMART    *bool
}

func addProbeFlags(fs *flag.FlagSet) probeFlags {
	return probeFlags{
		configPath:   fs.String("config", defaultConfigPath, "path to the policy config file"),
		ipmitoolPath: fs.String("ipmitool", "", "path to the ipmitool binary (default: from the policy file)"),
		smartctlPath: fs.String("smartctl", "", "path to the smartctl binary (default: from the policy file)"),
		skipIPMI:     fs.Bool("skip-ipmi", false, "skip IPMI sensor discovery"),
		skipSMART:    fs.Bool("skip-smart", false, "skip SMART disk discovery"),
	}
}

// loadPolicyOrDefault reads the policy file if it exists, otherwise returns
// defaults, so probe-only commands work on a fresh install.
func loadPolicyOrDefault(path string) (*model.Config, bool) {
	cfg, err := model.Load(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			def := model.Default()
			return &def, false
		}
		// An unreadable/invalid policy is a real error; surface it.
		fmt.Fprintf(os.Stderr, "warning: could not read policy %s (%v); falling back to defaults\n", path, err)
		def := model.Default()
		return &def, false
	}
	return cfg, true
}

func (p probeFlags) options(cfg *model.Config) discover.Options {
	ipmitool := cfg.IpmitoolPath
	if *p.ipmitoolPath != "" {
		ipmitool = *p.ipmitoolPath
	}
	smartctl := cfg.SmartctlPath
	if *p.smartctlPath != "" {
		smartctl = *p.smartctlPath
	}
	return discover.Options{
		IpmitoolPath: ipmitool,
		SmartctlPath: smartctl,
		SkipIPMI:     *p.skipIPMI || cfg.Inventory.SkipIPMI,
		SkipSMART:    *p.skipSMART || cfg.Inventory.SkipSMART,
		Logf:         func(format string, args ...interface{}) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	}
}

func cmdDiscover(args []string) error {
	fs := flag.NewFlagSet("discover", flag.ExitOnError)
	pf := addProbeFlags(fs)
	force := fs.Bool("force", false, "overwrite an existing policy file with freshly generated defaults (resets curves, thresholds and reporting)")
	forceReset := fs.Bool("force-reset", false, "deprecated alias for --force")
	diff := fs.Bool("diff", false, "report drift against the approved inventory and change nothing (exit 2 if any)")
	fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cfg, exists := loadPolicyOrDefault(*pf.configPath)
	invPath := cfg.InventoryPath(*pf.configPath)

	res, err := discover.Probe(ctx, pf.options(cfg))
	if err != nil {
		return err
	}
	fmt.Printf("\nDiscovered %d sensor(s): %d IPMI, %d disk(s).\n", len(res.Inventory.Sensors), res.Report.IPMICount, res.Report.DiskCount)

	approved, loadErr := inventory.Load(invPath)
	if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		return loadErr
	}
	drift := inventory.Diff(approved, res.Inventory)
	drift.Incomplete = append(drift.Incomplete, res.Report.IncompleteReasons()...)

	reportDrift(approved, invPath, drift, res.Report)

	if *diff {
		if drift.RequiresApproval() {
			os.Exit(exitDrift)
		}
		return nil
	}

	if *forceReset && !*force {
		fmt.Fprintln(os.Stderr, "note: --force-reset is deprecated; treating it as --force")
		*force = true
	}
	if !exists || *force {
		newCfg := model.Default()
		newCfg.Version = 2
		newCfg.IpmitoolPath = cfg.IpmitoolPath
		newCfg.SmartctlPath = cfg.SmartctlPath
		newCfg.Groups = discover.DefaultPolicyGroups()
		if exists {
			fmt.Fprintf(os.Stderr, "warning: --force resets curves, thresholds and reporting in %s to defaults\n", *pf.configPath)
		}
		if err := os.MkdirAll(dirOf(*pf.configPath), 0o755); err != nil {
			return fmt.Errorf("creating config directory: %w", err)
		}
		if err := model.Save(*pf.configPath, &newCfg, true); err != nil {
			return err
		}
		fmt.Printf("\nWrote default policy %s (%d class-based groups).\n", *pf.configPath, len(newCfg.Groups))
	} else {
		fmt.Printf("\nPolicy file %s already exists; left untouched.\n", *pf.configPath)
	}

	fmt.Println("\nNext steps:")
	fmt.Printf("  1. Review the hardware above, then approve it:\n     dellfanctl inventory approve --config %s --yes\n", *pf.configPath)
	fmt.Printf("  2. Dry-run before trusting it:\n     dellfanctl run --config %s --dry-run\n", *pf.configPath)
	fmt.Printf("  3. Start the service when you are happy.\n")
	if drift.RequiresApproval() {
		fmt.Println("\nUntil the inventory is approved, 'run' keeps the iDRAC in automatic mode.")
		os.Exit(exitDrift)
	}
	return nil
}

func reportDrift(approved *inventory.Inventory, invPath string, drift inventory.Drift, report discover.ProbeReport) {
	fmt.Println()
	if approved == nil {
		fmt.Printf("Approved inventory: none yet (%s)\n", invPath)
	} else {
		fmt.Printf("Approved inventory: %s (%d sensors, approved %s by %s)\n",
			invPath, len(approved.Sensors), approved.ApprovedAt.Format(time.RFC3339), approved.ApprovedBy)
	}
	if !drift.RequiresApproval() {
		fmt.Println("No drift: live hardware matches the approved inventory and the probe was complete.")
		return
	}
	added, missing, replaced, reclassified, changed := drift.Counts()
	fmt.Printf("Drift: %d added, %d missing, %d replaced, %d reclassified, %d changed, %d incomplete\n",
		added, missing, replaced, reclassified, changed, len(drift.Incomplete))
	fmt.Println()
	for _, line := range drift.Lines() {
		fmt.Println("  " + line)
	}
	if len(report.Warnings) > 0 {
		fmt.Println()
		for _, w := range report.Warnings {
			fmt.Println("  warning: " + w)
		}
	}
}

func cmdInventory(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: dellfanctl inventory <status|diff|approve> [flags]")
	}
	switch args[0] {
	case "status", "diff":
		return cmdInventoryStatus(args[0], args[1:])
	case "approve":
		return cmdInventoryApprove(args[1:])
	default:
		return fmt.Errorf("unknown inventory subcommand %q (want status, diff or approve)", args[0])
	}
}

func cmdInventoryStatus(name string, args []string) error {
	fs := flag.NewFlagSet("inventory "+name, flag.ExitOnError)
	pf := addProbeFlags(fs)
	fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cfg, _ := loadPolicyOrDefault(*pf.configPath)
	invPath := cfg.InventoryPath(*pf.configPath)

	res, err := discover.Probe(ctx, pf.options(cfg))
	if err != nil {
		return err
	}
	approved, loadErr := inventory.Load(invPath)
	if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		return loadErr
	}
	drift := inventory.Diff(approved, res.Inventory)
	drift.Incomplete = append(drift.Incomplete, res.Report.IncompleteReasons()...)

	fmt.Printf("Discovered %d sensor(s): %d IPMI, %d disk(s).\n", len(res.Inventory.Sensors), res.Report.IPMICount, res.Report.DiskCount)
	reportDrift(approved, invPath, drift, res.Report)

	if drift.RequiresApproval() {
		fmt.Printf("\nManual fan control is blocked until this is approved:\n  dellfanctl inventory approve --config %s --yes\n", *pf.configPath)
		os.Exit(exitDrift)
	}
	return nil
}

func cmdInventoryApprove(args []string) error {
	fs := flag.NewFlagSet("inventory approve", flag.ExitOnError)
	pf := addProbeFlags(fs)
	yes := fs.Bool("yes", false, "required: confirm adopting current hardware as the approved inventory")
	allowIncomplete := fs.Bool("allow-incomplete", false, "approve even though the probe could not read everything (not recommended)")
	fs.Parse(args)

	if !*yes {
		return fmt.Errorf("refusing to approve without --yes: run 'dellfanctl inventory status' first, then re-run with --yes")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cfg, _ := loadPolicyOrDefault(*pf.configPath)
	invPath := cfg.InventoryPath(*pf.configPath)

	res, err := discover.Probe(ctx, pf.options(cfg))
	if err != nil {
		return err
	}
	if reasons := res.Report.IncompleteReasons(); len(reasons) > 0 && !*allowIncomplete {
		fmt.Println("Discovery is incomplete, so the probe is not a trustworthy picture of the hardware:")
		for _, reason := range reasons {
			fmt.Println("  - " + reason)
		}
		return fmt.Errorf("refusing to approve an incomplete probe (pass --allow-incomplete if you really mean it)")
	}

	approved, loadErr := inventory.Load(invPath)
	if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		return loadErr
	}
	drift := inventory.Diff(approved, res.Inventory)
	reportDrift(approved, invPath, drift, res.Report)

	host, _ := os.Hostname()
	next, rep := inventory.Approve(approved, res.Inventory, time.Now(), "cli", host)
	if err := inventory.Save(invPath, next); err != nil {
		return err
	}

	fmt.Printf("\n%s\nWrote %s\n", rep.String(), invPath)
	if len(rep.RemovedIDs) > 0 {
		fmt.Printf("Removed sensor ids: %v\n", rep.RemovedIDs)
	}
	fmt.Println("Policy (curves, thresholds, groups, reporting) was not modified.")
	fmt.Printf("Verify with: dellfanctl run --config %s --dry-run\n", *pf.configPath)
	return nil
}
