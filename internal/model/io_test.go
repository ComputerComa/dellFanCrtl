package model

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveSetsFilePermissionsOnNewFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := validConfig()
	if err := Save(path, &cfg, false); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("new config file mode = %o, want 0600", perm)
	}
}

// TestSaveFixesPermissionsOnExistingFile guards against a real bug: a file
// that already exists with looser permissions keeps its original mode across os.WriteFile - that call only
// applies the given permission bits when *creating* a file. Save must fix
// the mode explicitly rather than assume WriteFile did.
func TestSaveFixesPermissionsOnExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("stale: true\n"), 0o644); err != nil {
		t.Fatalf("seeding existing file: %v", err)
	}
	cfg := validConfig()
	if err := Save(path, &cfg, true); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("overwritten config file mode = %o, want 0600", perm)
	}
}

func TestSaveRefusesToOverwriteWithoutForce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := validConfig()
	if err := Save(path, &cfg, false); err != nil {
		t.Fatalf("first Save: %v", err)
	}
	if err := Save(path, &cfg, false); err == nil {
		t.Fatal("expected Save without overwrite to refuse an existing file")
	}
}

func TestLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := validConfig()
	if err := Save(path, &cfg, false); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.Sensors) != len(cfg.Sensors) || len(loaded.Groups) != len(cfg.Groups) {
		t.Errorf("round-tripped config mismatch: sensors=%d groups=%d, want sensors=%d groups=%d",
			len(loaded.Sensors), len(loaded.Groups), len(cfg.Sensors), len(cfg.Groups))
	}
}

func TestLoadDefaultsLegacyFanNamesCompatWhenAbsent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	b := []byte("version: 1\n" +
		"ipmitool_path: ipmitool\n" +
		"smartctl_path: smartctl\n" +
		"poll_interval: 5s\n" +
		"dell:\n" +
		"  manual_mode_cmd: [\"0x30\", \"0x30\", \"0x01\", \"0x00\"]\n" +
		"  auto_mode_cmd: [\"0x30\", \"0x30\", \"0x01\", \"0x01\"]\n" +
		"  set_speed_prefix: [\"0x30\", \"0x30\", \"0x02\"]\n" +
		"  zones: [\"0xff\"]\n" +
		"smoothing:\n" +
		"  ema_alpha: 0.35\n" +
		"  max_step_up_pct: 6\n" +
		"  max_step_down_pct: 3\n" +
		"  min_change_pct: 1\n" +
		"  min_fan_pct: 12\n" +
		"  max_fan_pct: 100\n" +
		"  ramp_down_hold_ticks: 6\n" +
		"safety:\n" +
		"  global_crit_c: 75\n" +
		"  recover_hysteresis_c: 8\n" +
		"  recover_good_ticks: 12\n" +
		"  max_consecutive_errors: 5\n" +
		"  revert_on_exit: true\n" +
		"sensors: []\n" +
		"groups: []\n" +
		"logging:\n" +
		"  level: info\n" +
		"statsd:\n" +
		"  enabled: false\n" +
		"  addr: 127.0.0.1:8125\n" +
		"  prefix: dellfanctl\n" +
		"prometheus:\n" +
		"  enabled: false\n" +
		"  listen_addr: 0.0.0.0:9836\n")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !loaded.Compat.LegacyFanNames {
		t.Fatal("compat.legacy_fan_names = false, want true when field is absent")
	}
}
