package webui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"dellfanctl/internal/inventory"
	"dellfanctl/internal/model"
	"dellfanctl/internal/state"
)

type fakeBackend struct {
	snap         state.Snapshot
	hasSnap      bool
	policy       *model.Config
	saved        *model.Config
	approved     *inventory.Inventory
	gate         state.GateStatus
	approveCalls int
	approveErr   error
	rescanCalls  int
}

func (f *fakeBackend) Snapshot() (state.Snapshot, bool) { return f.snap, f.hasSnap }
func (f *fakeBackend) Policy() *model.Config            { return f.policy }
func (f *fakeBackend) PolicyPath() string               { return "/etc/dellfanctl/config.yaml" }
func (f *fakeBackend) SavePolicy(cfg *model.Config) error {
	f.saved = cfg
	return nil
}
func (f *fakeBackend) InventoryPath() string                   { return "/etc/dellfanctl/inventory.yaml" }
func (f *fakeBackend) Approved() (*inventory.Inventory, error) { return f.approved, nil }
func (f *fakeBackend) Gate() state.GateStatus                  { return f.gate }
func (f *fakeBackend) Rescan(context.Context) (state.GateStatus, error) {
	f.rescanCalls++
	return f.gate, nil
}
func (f *fakeBackend) Approve(context.Context, string) (inventory.ApprovalReport, error) {
	f.approveCalls++
	if f.approveErr != nil {
		return inventory.ApprovalReport{}, f.approveErr
	}
	return inventory.ApprovalReport{Kept: 3, Added: 1, Removed: 0}, nil
}

func newTestServer(t *testing.T, backend Backend, cfg model.WebUI) *httptest.Server {
	t.Helper()
	server, err := NewServer(backend, cfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func testPolicy() *model.Config {
	cfg := model.Default()
	cfg.Groups = []model.Group{{
		Name: "disks", Classes: []model.SensorClass{model.ClassDisk}, Aggregation: model.AggAvg,
		Enabled: true, Curve: []model.CurvePoint{{TempC: 25, FanPct: 20}, {TempC: 55, FanPct: 100}},
	}}
	return &cfg
}

func TestParseCurve(t *testing.T) {
	points, err := parseCurve("55,100\n25,20\n\n 35 , 30 ")
	if err != nil {
		t.Fatalf("parseCurve: %v", err)
	}
	if len(points) != 3 {
		t.Fatalf("expected 3 points, got %d", len(points))
	}
	if points[0].TempC != 25 || points[2].TempC != 55 {
		t.Fatalf("curve points must be sorted by temperature, got %+v", points)
	}

	if _, err := parseCurve("30"); err == nil {
		t.Error("a single-value line must be rejected")
	}
	if _, err := parseCurve("30,abc"); err == nil {
		t.Error("a non-numeric fan percent must be rejected")
	}
	if _, err := parseCurve("30,140"); err == nil {
		t.Error("a fan percent above 100 must be rejected")
	}
	if _, err := parseCurve("  \n "); err == nil {
		t.Error("an empty curve must be rejected")
	}
}

func TestParseClassesRejectsUnknown(t *testing.T) {
	classes, err := parseClasses("cpu, disk")
	if err != nil {
		t.Fatalf("parseClasses: %v", err)
	}
	if len(classes) != 2 || classes[0] != model.ClassCPU || classes[1] != model.ClassDisk {
		t.Fatalf("unexpected classes: %v", classes)
	}
	if _, err := parseClasses("gpu"); err == nil {
		t.Fatal("unknown class must be rejected")
	}
}

func TestParseGroupsForm(t *testing.T) {
	form := url.Values{}
	form.Set("group.count", "2")
	form.Set("group.0.name", "disks")
	form.Set("group.0.enabled", "on")
	form.Set("group.0.classes", "disk")
	form.Set("group.0.aggregation", "avg")
	form.Set("group.0.curve", "25,20\n55,100")
	form.Set("group.0.sensor_ids", "smart-disk-1, smart-disk-2")
	// group.1 is the trailing "add a group" card with an empty name.
	form.Set("group.1.name", "")
	form.Set("group.1.classes", "disk")

	req := httptest.NewRequest(http.MethodPost, "/groups", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}

	groups, err := parseGroupsForm(req)
	if err != nil {
		t.Fatalf("parseGroupsForm: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("expected the unnamed card to be skipped, got %d groups", len(groups))
	}
	g := groups[0]
	if !g.Enabled || g.Aggregation != model.AggAvg || len(g.Curve) != 2 {
		t.Fatalf("unexpected group: %+v", g)
	}
	if len(g.SensorIDs) != 2 || g.SensorIDs[0] != "smart-disk-1" {
		t.Fatalf("explicit ids not parsed: %v", g.SensorIDs)
	}
}

func TestAPIState(t *testing.T) {
	backend := &fakeBackend{hasSnap: true, policy: testPolicy(), snap: state.Snapshot{Mode: state.ModeAutoPending, Reason: "drive replaced"}}
	ts := newTestServer(t, backend, model.WebUI{})

	res, err := http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	var snap state.Snapshot
	if err := json.NewDecoder(res.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.Mode != state.ModeAutoPending || snap.Reason != "drive replaced" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}

func TestAPIStateWithoutTick(t *testing.T) {
	backend := &fakeBackend{policy: testPolicy()}
	ts := newTestServer(t, backend, model.WebUI{})

	res, err := http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", res.StatusCode)
	}
}

func TestAPIApprove(t *testing.T) {
	backend := &fakeBackend{policy: testPolicy()}
	ts := newTestServer(t, backend, model.WebUI{})

	res, err := http.Post(ts.URL+"/api/inventory/approve", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("status = %d, want 200: %s", res.StatusCode, body)
	}
	if backend.approveCalls != 1 {
		t.Fatalf("approve called %d times, want 1", backend.approveCalls)
	}
}

func TestApproveFormRequiresConfirmation(t *testing.T) {
	backend := &fakeBackend{policy: testPolicy()}
	ts := newTestServer(t, backend, model.WebUI{})

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.PostForm(ts.URL+"/inventory/approve", url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if backend.approveCalls != 0 {
		t.Fatal("approval must require explicit confirmation")
	}
	if location := res.Header.Get("Location"); !strings.Contains(location, "err=") {
		t.Fatalf("expected an error redirect, got %q", location)
	}
}

func TestTokenAuth(t *testing.T) {
	backend := &fakeBackend{hasSnap: true, policy: testPolicy()}
	ts := newTestServer(t, backend, model.WebUI{AuthToken: "s3cret"})

	res, err := http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", res.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	res2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res2.Body.Close()
	if res2.StatusCode != http.StatusOK {
		t.Fatalf("authenticated status = %d, want 200", res2.StatusCode)
	}
}

func TestAPIPutGroupsSavesPolicy(t *testing.T) {
	backend := &fakeBackend{policy: testPolicy()}
	ts := newTestServer(t, backend, model.WebUI{})

	body := `[{"name":"cpu","classes":["cpu"],"aggregation":"max","enabled":true,"curve":[{"temp_c":30,"fan_pct":20},{"temp_c":80,"fan_pct":100}]}]`
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/groups", strings.NewReader(body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(res.Body)
		t.Fatalf("status = %d, want 200: %s", res.StatusCode, payload)
	}
	if backend.saved == nil || len(backend.saved.Groups) != 1 || backend.saved.Groups[0].Name != "cpu" {
		t.Fatalf("policy was not saved as expected: %+v", backend.saved)
	}
}

func TestDashboardRendersPendingState(t *testing.T) {
	backend := &fakeBackend{
		hasSnap: true,
		policy:  testPolicy(),
		snap: state.Snapshot{
			Mode: state.ModeAutoPending, Reason: "hardware differs from the approved inventory",
			PendingApproval: true,
			Gate:            state.GateStatus{Pending: true, Lines: []string{"+ added Disk 5"}},
		},
	}
	ts := newTestServer(t, backend, model.WebUI{})

	res, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	page := string(body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	for _, want := range []string{"approval required", "hardware differs from the approved inventory", "Review and approve"} {
		if !strings.Contains(page, want) {
			t.Errorf("dashboard is missing %q:\n%s", want, page)
		}
	}
}
