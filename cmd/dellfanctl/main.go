// Command dellfanctl discovers IPMI/SMART sensors on a Dell PowerEdge
// server, maintains an operator-approved hardware inventory, and can run as
// a service that puts the iDRAC into manual fan control and drives fan
// speed from a smoothed, curve-based control loop with a safety fallback
// back to automatic control.
//
// The daemon never enters manual fan control while live hardware differs
// from the approved inventory or while discovery is incomplete: the iDRAC
// stays in automatic mode and the pending state is reported everywhere
// (logs, metrics, MQTT, Zabbix, status file, web UI) until an operator
// explicitly approves.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"dellfanctl/internal/app"
	"dellfanctl/internal/ipmi"
	"dellfanctl/internal/model"
	"dellfanctl/internal/version"
)

const defaultConfigPath = "/etc/dellfanctl/config.yaml"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "discover":
		err = cmdDiscover(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "revert":
		err = cmdRevert(os.Args[2:])
	case "set-speed":
		err = cmdSetSpeed(os.Args[2:])
	case "inventory":
		err = cmdInventory(os.Args[2:])
	case "migrate":
		err = cmdMigrate(os.Args[2:])
	case "status":
		err = cmdStatus(os.Args[2:])
	case "install-service":
		err = cmdInstallService(os.Args[2:])
	case "version":
		fmt.Println("dellfanctl " + version.Version)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `dellfanctl - discover sensors and control Dell iDRAC fan speed via ipmitool

Usage:
  dellfanctl discover [flags]        probe hardware, show drift, write a default policy if none exists
  dellfanctl inventory status [flags] show the approved inventory and any drift (exit 2 if pending)
  dellfanctl inventory approve [flags] adopt current hardware as the approved inventory
  dellfanctl migrate [flags]         convert a pre-v2 config into policy + approved inventory
  dellfanctl run [flags]             run the fan control loop (the "auto mode")
  dellfanctl status [flags]          print the running daemon's last status snapshot
  dellfanctl revert [flags]          immediately hand fan control back to the iDRAC
  dellfanctl set-speed <pct> [flags] set a fixed manual fan speed once, for testing
  dellfanctl install-service [flags] write a systemd unit file
  dellfanctl version

Run 'dellfanctl <command> -h' for flags on a given command.

'dellfanctl run' will NOT enter manual fan control until live hardware matches
the approved inventory. Until then the iDRAC stays in automatic mode and the
daemon reports the pending state; approve it with 'dellfanctl inventory approve'.

Always test a new config with 'dellfanctl run --dry-run' before running for
real, and keep physical access to the machine in case fans need a manual
BIOS/iDRAC reset.
`)
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[:i]
		}
	}
	return "."
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath, "path to the policy config file")
	dryRun := fs.Bool("dry-run", false, "log actions without executing any ipmitool commands")
	once := fs.Bool("once", false, "run a single poll/decide/apply cycle and exit, instead of looping")
	noAutoMigrate := fs.Bool("no-auto-migrate", false, "do not adopt a legacy 'sensors:' block as the approved inventory")
	fs.Parse(args)

	cfg, err := model.Load(*configPath)
	if err != nil {
		return err
	}
	log := newLogger(cfg.Logging.Level)

	application, err := app.New(app.Options{
		ConfigPath:    *configPath,
		DryRun:        *dryRun,
		NoAutoMigrate: *noAutoMigrate,
		Log:           log,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return application.Run(ctx, *once)
}

func cmdRevert(args []string) error {
	fs := flag.NewFlagSet("revert", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath, "path to the config file")
	ipmitoolPath := fs.String("ipmitool", "", "path to ipmitool (overrides config)")
	fs.Parse(args)

	dell := model.Default().Dell
	bin := "ipmitool"
	if cfg, err := model.Load(*configPath); err == nil {
		dell = cfg.Dell
		bin = cfg.IpmitoolPath
	}
	if *ipmitoolPath != "" {
		bin = *ipmitoolPath
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := ipmi.SetAutoMode(ctx, bin, dell); err != nil {
		return err
	}
	fmt.Println("fan control returned to iDRAC automatic mode")
	return nil
}

func cmdSetSpeed(args []string) error {
	fs := flag.NewFlagSet("set-speed", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath, "path to the config file")
	yes := fs.Bool("yes", false, "required: confirms you want to directly set a manual fan speed")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: dellfanctl set-speed <percent> --yes")
	}
	if !*yes {
		return fmt.Errorf("refusing to set fan speed without --yes (this immediately changes real fan speed)")
	}
	var pct int
	if _, err := fmt.Sscanf(fs.Arg(0), "%d", &pct); err != nil {
		return fmt.Errorf("invalid percent %q", fs.Arg(0))
	}

	cfg, err := model.Load(*configPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := ipmi.SetManualMode(ctx, cfg.IpmitoolPath, cfg.Dell); err != nil {
		return err
	}
	if err := ipmi.SetFanPercent(ctx, cfg.IpmitoolPath, cfg.Dell, pct); err != nil {
		return err
	}
	fmt.Printf("manual mode enabled, fan speed set to %d%%\n", pct)
	fmt.Println("remember: this stays in manual mode until you run 'dellfanctl revert' or start 'dellfanctl run'")
	return nil
}
