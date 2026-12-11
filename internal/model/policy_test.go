package model

import "testing"

func policySensors() []Sensor {
	return []Sensor{
		{ID: "cpu1", Name: "CPU1 Temp", Class: ClassCPU, Source: SourceIPMI, IPMIName: "Temp", Occurrence: 1},
		{ID: "cpu2", Name: "CPU2 Temp", Class: ClassCPU, Source: SourceIPMI, IPMIName: "Temp", Occurrence: 2},
		{ID: "disk1", Name: "Disk 1 Temp", Class: ClassDisk, Source: SourceSMART, Device: "/dev/bus/0", DeviceType: "megaraid,1"},
		{ID: "disk2", Name: "Disk 2 Temp", Class: ClassDisk, Source: SourceSMART, Device: "/dev/bus/0", DeviceType: "megaraid,2"},
		{ID: "fan1", Name: "Fan1 RPM", Class: ClassFanRPM, Source: SourceIPMI, IPMIName: "Fan1 RPM"},
	}
}

func TestResolveGroupsFollowsInventory(t *testing.T) {
	groups := []Group{
		{Name: "cpu", Classes: []SensorClass{ClassCPU}},
		{Name: "disks", Classes: []SensorClass{ClassDisk}},
		{Name: "nvme", Match: `^Disk 2 `},
		{Name: "pinned", SensorIDs: []string{"fan1"}},
		{Name: "gone", SensorIDs: []string{"no-such-sensor"}},
	}
	resolved, unresolved := ResolveGroups(groups, policySensors())

	byName := map[string]Group{}
	for _, g := range resolved {
		byName[g.Name] = g
	}
	if len(byName["cpu"].SensorIDs) != 2 {
		t.Errorf("cpu group should pick up both CPUs from the inventory, got %v", byName["cpu"].SensorIDs)
	}
	if len(byName["disks"].SensorIDs) != 2 {
		t.Errorf("disks group should pick up both disks, got %v", byName["disks"].SensorIDs)
	}
	if got := byName["nvme"].SensorIDs; len(got) != 1 || got[0] != "disk2" {
		t.Errorf("match selector resolved to %v, want [disk2]", got)
	}
	if got := byName["pinned"].SensorIDs; len(got) != 1 || got[0] != "fan1" {
		t.Errorf("explicit sensor_ids resolved to %v, want [fan1]", got)
	}
	if len(unresolved) != 1 || unresolved[0] != "gone->no-such-sensor" {
		t.Errorf("expected the dangling reference to be reported, got %v", unresolved)
	}
}

func TestResolveGroupsSkipsDisabledSensors(t *testing.T) {
	sensors := policySensors()
	sensors[2].Disabled = true // disk1

	resolved, _ := ResolveGroups([]Group{{Name: "disks", Classes: []SensorClass{ClassDisk}}}, sensors)
	if got := resolved[0].SensorIDs; len(got) != 1 || got[0] != "disk2" {
		t.Fatalf("disabled sensor should not join a group, got %v", got)
	}
}

func TestApplyOverridesByIDIdentityAndRegex(t *testing.T) {
	sensors := policySensors()
	warn, crit := 45.0, 55.0
	disabled := true
	overrides := []SensorOverride{
		{Sensor: "cpu1", WarnC: &warn},
		{Sensor: "smart:/dev/bus/0:megaraid,2", CritC: &crit},
		{Sensor: `^Disk 1 `, Disabled: &disabled},
	}

	out, err := ApplyOverrides(sensors, overrides)
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	if out[0].WarnC != 45 {
		t.Errorf("override by id not applied: %+v", out[0])
	}
	if out[3].CritC != 55 {
		t.Errorf("override by identity key not applied: %+v", out[3])
	}
	if !out[2].Disabled {
		t.Errorf("override by name regex not applied: %+v", out[2])
	}
	if sensors[0].WarnC != 0 {
		t.Error("ApplyOverrides must not modify its input")
	}
}

func TestApplyOverridesLaterEntriesWin(t *testing.T) {
	first, second := 40.0, 50.0
	out, err := ApplyOverrides(policySensors(), []SensorOverride{
		{Sensor: "cpu1", WarnC: &first},
		{Sensor: "cpu1", WarnC: &second},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out[0].WarnC != 50 {
		t.Fatalf("later override should win, got %v", out[0].WarnC)
	}
}

func TestMarkRequiredDerivesFromGroupsAndFans(t *testing.T) {
	sensors := policySensors()
	groups := []Group{
		{Name: "cpu", Classes: []SensorClass{ClassCPU}, Enabled: true},
		{Name: "disks", Classes: []SensorClass{ClassDisk}, Enabled: false},
	}
	resolved, _ := ResolveGroups(groups, sensors)
	MarkRequired(sensors, resolved, nil)

	byID := map[string]Sensor{}
	for _, s := range sensors {
		byID[s.ID] = s
	}
	if !byID["cpu1"].Required {
		t.Error("sensor in an enabled group must be required")
	}
	if byID["disk1"].Required {
		t.Error("sensor whose group is disabled must not be required")
	}
	if !byID["fan1"].Required {
		t.Error("fan RPM sensors must always be required")
	}
}

func TestMarkRequiredHonoursOverridePin(t *testing.T) {
	sensors := policySensors()
	pin := true
	unpin := false
	resolved, _ := ResolveGroups([]Group{{Name: "cpu", Classes: []SensorClass{ClassCPU}, Enabled: true}}, sensors)

	MarkRequired(sensors, resolved, []SensorOverride{{Sensor: "disk1", Required: &pin}})
	if !sensors[2].Required {
		t.Error("required: true override must pin a sensor even outside enabled groups")
	}

	sensors2 := policySensors()
	resolved2, _ := ResolveGroups([]Group{{Name: "cpu", Classes: []SensorClass{ClassCPU}, Enabled: true}}, sensors2)
	MarkRequired(sensors2, resolved2, []SensorOverride{{Sensor: "cpu1", Required: &unpin}})
	if sensors2[0].Required {
		t.Error("required: false override must unpin a sensor")
	}
}

func TestValidateRejectsGroupWithoutSelector(t *testing.T) {
	cfg := Default()
	cfg.Groups = []Group{{Name: "orphan", Enabled: true, Aggregation: AggMax, Curve: []CurvePoint{{TempC: 30, FanPct: 20}}}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an enabled group with no selector to be rejected")
	}
}

func TestValidateAcceptsClassBasedGroup(t *testing.T) {
	cfg := Default()
	cfg.Groups = []Group{{
		Name: "disks", Classes: []SensorClass{ClassDisk}, Aggregation: AggAvg, Enabled: true,
		Curve: []CurvePoint{{TempC: 25, FanPct: 20}, {TempC: 55, FanPct: 100}},
	}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("class-based group should validate: %v", err)
	}
}

func TestValidateRejectsUnknownClassAndBadPattern(t *testing.T) {
	cfg := Default()
	cfg.Groups = []Group{{Name: "x", Classes: []SensorClass{"gpu"}, Enabled: true, Aggregation: AggMax,
		Curve: []CurvePoint{{TempC: 30, FanPct: 20}}}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an unknown sensor class to be rejected")
	}

	cfg.Groups = []Group{{Name: "x", Match: "([", Enabled: true, Aggregation: AggMax,
		Curve: []CurvePoint{{TempC: 30, FanPct: 20}}}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an invalid match pattern to be rejected")
	}
}

func TestInventoryPathDefaults(t *testing.T) {
	cfg := Default()
	if got := cfg.InventoryPath("/etc/dellfanctl/config.yaml"); got != "/etc/dellfanctl/inventory.yaml" {
		t.Fatalf("default inventory path = %q", got)
	}
	cfg.Inventory.Path = "/var/lib/dellfanctl/inv.yaml"
	if got := cfg.InventoryPath("/etc/dellfanctl/config.yaml"); got != "/var/lib/dellfanctl/inv.yaml" {
		t.Fatalf("explicit inventory path = %q", got)
	}
	if got := cfg.StatusFilePath("/etc/dellfanctl/config.yaml"); got != "/var/lib/dellfanctl/status.json" {
		t.Fatalf("default status path = %q", got)
	}
}

func TestSensorIdentityAndUnit(t *testing.T) {
	sensors := policySensors()
	if got := sensors[0].Identity(); got != "ipmi:Temp:1" {
		t.Errorf("ipmi identity = %q", got)
	}
	if got := sensors[2].Identity(); got != "smart:/dev/bus/0:megaraid,1" {
		t.Errorf("smart identity = %q", got)
	}
	if got := sensors[0].Unit(); got != "°C" {
		t.Errorf("cpu unit = %q", got)
	}
	if got := sensors[4].Unit(); got != "RPM" {
		t.Errorf("fan unit = %q", got)
	}
}
