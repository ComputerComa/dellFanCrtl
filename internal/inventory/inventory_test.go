package inventory

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"dellfanctl/internal/model"
)

func disk(id, slot, modelName, serial string) model.Sensor {
	return model.Sensor{
		ID:         id,
		Name:       "Disk " + slot + " Temp (" + modelName + ")",
		Class:      model.ClassDisk,
		Source:     model.SourceSMART,
		Device:     "/dev/bus/0",
		DeviceType: "megaraid," + slot,
		Model:      modelName,
		Serial:     serial,
	}
}

func ipmiSensor(id, class string) model.Sensor {
	return model.Sensor{
		ID: id, Name: "CPU1 Temp", Class: model.SensorClass(class),
		Source: model.SourceIPMI, IPMIName: "Temp", Occurrence: 1, Entity: "3.1",
	}
}

func TestDiffDetectsSameBayDriveSwap(t *testing.T) {
	// The case the old code deliberately ignored: same controller slot,
	// different drive. Identity is unchanged, so this must show up as
	// "replaced", not as add+remove.
	approved := New([]model.Sensor{disk("smart-disk-1", "1", "ST4000VN008", "AAA")}, "probe")
	candidate := New([]model.Sensor{disk("smart-disk-1", "1", "ST8000NM0055", "BBB")}, "probe")

	drift := Diff(approved, candidate)
	if len(drift.Added) != 0 || len(drift.Missing) != 0 {
		t.Fatalf("a same-slot swap must not look like add+remove: added=%v missing=%v", drift.Added, drift.Missing)
	}
	if len(drift.Replaced) != 1 {
		t.Fatalf("expected one replaced sensor, got %+v", drift.Replaced)
	}
	if got := drift.Replaced[0].Fields; len(got) != 2 {
		t.Fatalf("expected model and serial to be reported, got %v", got)
	}
	if !drift.RequiresApproval() {
		t.Fatal("a replaced drive must require approval")
	}
}

func TestDiffCategories(t *testing.T) {
	approved := New([]model.Sensor{
		disk("smart-disk-1", "1", "A", "1"),
		disk("smart-disk-2", "2", "B", "2"),
		ipmiSensor("ipmi-cpu1-temp", "cpu"),
	}, "probe")
	candidate := New([]model.Sensor{
		disk("smart-disk-1", "1", "A", "1"),   // unchanged
		disk("smart-disk-3", "3", "C", "3"),   // added
		ipmiSensor("ipmi-cpu1-temp", "board"), // reclassified
	}, "probe")

	drift := Diff(approved, candidate)
	if len(drift.Added) != 1 || drift.Added[0].DeviceType != "megaraid,3" {
		t.Fatalf("expected the new bay to be added, got %+v", drift.Added)
	}
	if len(drift.Missing) != 1 || drift.Missing[0].ID != "smart-disk-2" {
		t.Fatalf("expected bay 2 to be missing, got %+v", drift.Missing)
	}
	if len(drift.Reclassified) != 1 {
		t.Fatalf("expected one reclassified sensor, got %+v", drift.Reclassified)
	}
	if len(drift.Replaced) != 0 || len(drift.Changed) != 0 {
		t.Fatalf("unexpected replaced/changed entries: %+v %+v", drift.Replaced, drift.Changed)
	}
}

func TestDiffReportsIncompleteProbe(t *testing.T) {
	approved := New([]model.Sensor{disk("smart-disk-1", "1", "A", "1")}, "probe")
	candidate := New([]model.Sensor{disk("smart-disk-1", "1", "A", "1")}, "probe")
	drift := Diff(approved, candidate)
	drift.Incomplete = append(drift.Incomplete, "disk /dev/bus/0 (-d megaraid,9) could not be read: exit status 2")

	if drift.HasChanges() {
		t.Fatal("an unreadable device must not be reported as a sensor change")
	}
	if !drift.RequiresApproval() {
		t.Fatal("an incomplete probe must still block manual control")
	}
	if len(drift.Lines()) != 1 {
		t.Fatalf("expected the incomplete reason to be rendered, got %v", drift.Lines())
	}
}

func TestDiffWithNoApprovedInventory(t *testing.T) {
	candidate := New([]model.Sensor{disk("smart-disk-1", "1", "A", "1")}, "probe")
	drift := Diff(nil, candidate)
	if len(drift.Added) != 1 {
		t.Fatalf("expected everything to be added when nothing is approved, got %+v", drift)
	}
}

func TestApprovePreservesIDsAndAdoptsNewHardware(t *testing.T) {
	approved := New([]model.Sensor{
		disk("smart-disk-1", "1", "A", "1"),
		disk("smart-disk-2", "2", "B", "2"),
	}, "probe")
	candidate := New([]model.Sensor{
		disk("fresh-id-for-slot-1", "1", "A-NEW", "1-NEW"), // replaced in place
		disk("smart-disk-3", "3", "C", "3"),                // added
	}, "probe")

	next, rep := Approve(approved, candidate, time.Now(), "test", "node")

	if len(next.Sensors) != 2 {
		t.Fatalf("expected 2 sensors after approval, got %d", len(next.Sensors))
	}
	if next.Sensors[0].ID != "smart-disk-1" {
		t.Errorf("an existing sensor must keep its id, got %q", next.Sensors[0].ID)
	}
	if next.Sensors[0].Model != "A-NEW" || next.Sensors[0].Serial != "1-NEW" {
		t.Errorf("approved sensor must adopt the new hardware identity, got %+v", next.Sensors[0])
	}
	if next.Sensors[1].ID != "smart-disk-3" {
		t.Errorf("new sensor should keep its candidate id, got %q", next.Sensors[1].ID)
	}
	if rep.Kept != 1 || rep.Added != 1 || rep.Removed != 1 || rep.Replaced != 1 {
		t.Errorf("unexpected report: %+v", rep)
	}
	if len(rep.RemovedIDs) != 1 || rep.RemovedIDs[0] != "smart-disk-2" {
		t.Errorf("expected smart-disk-2 to be reported removed, got %v", rep.RemovedIDs)
	}
	if next.ApprovedBy != "test" || next.Host != "node" || next.ApprovedAt.IsZero() {
		t.Errorf("approval metadata missing: %+v", next)
	}
}

func TestApproveUniquifiesCollidingIDs(t *testing.T) {
	approved := New([]model.Sensor{disk("smart-disk-1", "1", "A", "1")}, "probe")
	candidate := New([]model.Sensor{
		disk("renamed", "1", "A", "1"),
		disk("smart-disk-1", "9", "Z", "9"), // collides with the kept id
	}, "probe")

	next, _ := Approve(approved, candidate, time.Now(), "test", "node")
	if next.Sensors[0].ID != "smart-disk-1" {
		t.Fatalf("kept sensor lost its id: %q", next.Sensors[0].ID)
	}
	if next.Sensors[1].ID == "smart-disk-1" {
		t.Fatalf("new sensor must not reuse an existing id: %q", next.Sensors[1].ID)
	}
}

func TestSaveLoadRoundTripAndMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inventory.yaml")
	if _, err := Load(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing inventory should report os.ErrNotExist, got %v", err)
	}
	if Exists(path) {
		t.Fatal("Exists must be false before the first save")
	}

	inv := New([]model.Sensor{disk("smart-disk-1", "1", "A", "1")}, "probe")
	inv.ApprovedAt = time.Now().UTC().Truncate(time.Second)
	inv.ApprovedBy = "test"
	if err := Save(path, inv); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !Exists(path) {
		t.Fatal("Exists must be true after saving")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("inventory file mode = %o, want 0600", perm)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.Sensors) != 1 || loaded.Sensors[0].Serial != "1" {
		t.Fatalf("round trip lost data: %+v", loaded.Sensors)
	}
	if !loaded.ApprovedAt.Equal(inv.ApprovedAt) || loaded.ApprovedBy != "test" {
		t.Errorf("round trip lost approval metadata: %+v", loaded)
	}
}

func TestFromConfigAdoptsLegacySensors(t *testing.T) {
	cfg := model.Default()
	cfg.Version = 1
	cfg.Sensors = []model.Sensor{disk("smart-disk-1", "1", "A", "1")}

	inv := FromConfig(&cfg, "migrate", "node")
	if len(inv.Sensors) != 1 || inv.Sensors[0].ID != "smart-disk-1" {
		t.Fatalf("legacy sensors were not adopted: %+v", inv.Sensors)
	}
	if inv.ApprovedAt.IsZero() || inv.Host != "node" {
		t.Errorf("migration metadata missing: %+v", inv)
	}
}
