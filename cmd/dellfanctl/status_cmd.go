package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"dellfanctl/internal/state"
)

func age(t time.Time) string {
	d := time.Since(t)
	if d < 0 {
		return "in the future"
	}
	return d.Round(time.Second).String()
}

// printStatus renders the daemon's last status snapshot for a terminal, and
// exits 2 when manual fan control is being withheld - the same convention
// as 'inventory status', so a cron job or monitoring check can use either.
func printStatus(body []byte) error {
	var snap state.Snapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		return fmt.Errorf("parsing status snapshot: %w", err)
	}

	fmt.Printf("mode:    %s\n", describeMode(snap.Mode))
	if snap.Reason != "" {
		fmt.Printf("reason:  %s\n", snap.Reason)
	}
	if !snap.Time.IsZero() {
		fmt.Printf("tick:    %s (%s ago)\n", snap.Time.Format(timeFormat), age(snap.Time))
	}
	if snap.HasPWM {
		fmt.Printf("fan:     desired %.1f%%, commanded %.1f%%\n", snap.PWMDesired, snap.PWMCommanded)
	} else {
		fmt.Println("fan:     not commanded (iDRAC automatic mode)")
	}

	fmt.Printf("drift:   %d added, %d missing, %d replaced, %d reclassified, %d changed, %d incomplete\n",
		snap.Gate.Counts.Added, snap.Gate.Counts.Missing, snap.Gate.Counts.Replaced,
		snap.Gate.Counts.Reclassified, snap.Gate.Counts.Changed, snap.Gate.Counts.Incomplete)
	for _, line := range snap.Gate.Lines {
		fmt.Println("  " + line)
	}

	if len(snap.Groups) > 0 {
		fmt.Println("\ngroups:")
		for _, g := range snap.Groups {
			state := "disabled"
			if g.Enabled {
				state = "enabled"
			}
			value := "-"
			if g.HasValue {
				value = fmt.Sprintf("%.1f -> %.0f%%", g.Value, g.FanPct)
			}
			fmt.Printf("  %-12s %-8s %-8s %-16s %s\n", g.Name, g.Aggregation, state, value, fmt.Sprintf("%d member(s)", len(g.Members)))
		}
	}

	if len(snap.Sensors) > 0 {
		fmt.Println("\nsensors:")
		for _, s := range snap.Sensors {
			reading := "-"
			if s.HasValue {
				reading = fmt.Sprintf("%.1f %s", s.Value, s.Unit)
			}
			flag := ""
			if s.Stale {
				flag = fmt.Sprintf(" STALE(%d)", s.StaleTicks)
			}
			fmt.Printf("  %-28s %-8s %-12s %s%s\n", s.Name, s.Class, reading, s.Address, flag)
		}
	}

	if snap.PendingApproval || snap.DiscoveryIncomplete {
		fmt.Println("\nManual fan control is blocked. Review and approve with:")
		fmt.Println("  dellfanctl inventory status")
		fmt.Println("  dellfanctl inventory approve --yes")
		os.Exit(exitDrift)
	}
	return nil
}

const timeFormat = "2006-01-02 15:04:05"

func describeMode(m state.Mode) string {
	switch m {
	case state.ModeManual:
		return "manual fan control"
	case state.ModeAutoPending:
		return "iDRAC automatic (inventory approval pending)"
	case state.ModeAutoIncomplete:
		return "iDRAC automatic (discovery incomplete)"
	case state.ModeAutoFallback:
		return "iDRAC automatic (safety fallback)"
	case state.ModeStarting:
		return "starting"
	default:
		return string(m)
	}
}
