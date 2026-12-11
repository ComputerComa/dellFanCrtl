// Package webui serves the operator interface: discovered hardware and live
// readings, inventory drift review and approval, group/curve editing, and
// reporting configuration.
//
// It binds to loopback by default and can require a bearer token, because
// approving an inventory change and editing fan curves are both privileged
// operations.
package webui

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"dellfanctl/internal/inventory"
	"dellfanctl/internal/model"
	"dellfanctl/internal/state"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Backend is what the UI needs from the running daemon. It is deliberately
// narrow so the UI and the control loop share one source of truth.
type Backend interface {
	Snapshot() (state.Snapshot, bool)
	Policy() *model.Config
	PolicyPath() string
	SavePolicy(cfg *model.Config) error
	InventoryPath() string
	Approved() (*inventory.Inventory, error)
	Gate() state.GateStatus
	Rescan(ctx context.Context) (state.GateStatus, error)
	Approve(ctx context.Context, by string) (inventory.ApprovalReport, error)
}

// Server is the HTTP interface.
type Server struct {
	backend Backend
	cfg     model.WebUI
	log     *slog.Logger
	server  *http.Server
	pages   map[string]*template.Template
}

type pageData struct {
	Title         string
	Snapshot      state.Snapshot
	HasSnapshot   bool
	Policy        *model.Config
	Approved      *inventory.Inventory
	Gate          state.GateStatus
	InventoryPath string
	PolicyPath    string
	Flash         string
	Error         string
	Now           time.Time
}

// NewServer builds the UI server. It does not bind until Start.
func NewServer(backend Backend, cfg model.WebUI, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	pages := make(map[string]*template.Template)
	for _, name := range []string{"dashboard", "hardware", "inventory", "groups", "reporting"} {
		tmpl, err := template.New("layout.html").Funcs(templateFuncs).ParseFS(assets,
			"templates/layout.html", "templates/partials.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parsing %s template: %w", name, err)
		}
		pages[name] = tmpl
	}
	return &Server{backend: backend, cfg: cfg, log: log, pages: pages}, nil
}

var templateFuncs = template.FuncMap{
	"fmtFloat": func(v float64) string { return fmt.Sprintf("%.1f", v) },
	"fmtPct":   func(v float64) string { return fmt.Sprintf("%.0f%%", v) },
	"join":     func(items []string, sep string) string { return joinStrings(items, sep) },
	"classes":  func(items []model.SensorClass) string { return joinClasses(items) },
	"modeLabel": func(m state.Mode) string {
		switch m {
		case state.ModeManual:
			return "manual fan control"
		case state.ModeAutoPending:
			return "iDRAC automatic - inventory approval pending"
		case state.ModeAutoIncomplete:
			return "iDRAC automatic - discovery incomplete"
		case state.ModeAutoFallback:
			return "iDRAC automatic - safety fallback"
		default:
			return string(m)
		}
	},
	"modeClass": func(m state.Mode) string {
		switch m {
		case state.ModeManual:
			return "ok"
		case state.ModeAutoFallback:
			return "bad"
		default:
			return "warn"
		}
	},
	"curveText": curveText,
}

// Handler builds the mux (including token auth when configured). Start uses
// it; tests can serve it directly.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleDashboard)
	mux.HandleFunc("GET /hardware", s.handleHardware)
	mux.HandleFunc("GET /inventory", s.handleInventory)
	mux.HandleFunc("GET /groups", s.handleGroups)
	mux.HandleFunc("GET /reporting", s.handleReporting)
	mux.HandleFunc("GET /static/", s.handleStatic)

	mux.HandleFunc("POST /groups", s.handleSaveGroupsForm)
	mux.HandleFunc("POST /reporting", s.handleSaveReportingForm)
	mux.HandleFunc("POST /inventory/approve", s.handleApproveForm)
	mux.HandleFunc("POST /inventory/rescan", s.handleRescanForm)

	mux.HandleFunc("GET /api/state", s.handleAPIState)
	mux.HandleFunc("GET /api/inventory", s.handleAPIInventory)
	mux.HandleFunc("GET /api/policy", s.handleAPIPolicy)
	mux.HandleFunc("PUT /api/groups", s.handleAPIPutGroups)
	mux.HandleFunc("PUT /api/reporting", s.handleAPIPutReporting)
	mux.HandleFunc("POST /api/inventory/approve", s.handleAPIApprove)
	mux.HandleFunc("POST /api/rescan", s.handleAPIRescan)

	if s.cfg.AuthToken != "" {
		return s.requireToken(mux)
	}
	return mux
}

// Start binds the listener and serves in the background.
func (s *Server) Start() error {
	listener, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return err
	}
	handler := s.Handler()

	s.server = &http.Server{
		Addr:              listener.Addr().String(),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		if err := s.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			s.log.Warn("web UI stopped", "error", err)
		}
	}()
	s.log.Info("web UI listening", "addr", listener.Addr().String(), "auth", s.cfg.AuthToken != "")
	return nil
}

// Addr returns the bound address (valid after Start).
func (s *Server) Addr() string {
	if s.server == nil {
		return ""
	}
	return s.server.Addr
}

// Close stops the server.
func (s *Server) Close() error {
	if s == nil || s.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.server.Shutdown(ctx)
}

func (s *Server) requireToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := ""
		if auth := r.Header.Get("Authorization"); len(auth) > 7 && auth[:7] == "Bearer " {
			token = auth[7:]
		}
		if token == "" {
			token = r.URL.Query().Get("token")
		}
		if token != s.cfg.AuthToken {
			w.Header().Set("WWW-Authenticate", `Bearer realm="dellfanctl"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) data(title string) pageData {
	snap, ok := s.backend.Snapshot()
	approved, _ := s.backend.Approved()
	return pageData{
		Title:         title,
		Snapshot:      snap,
		HasSnapshot:   ok,
		Policy:        s.backend.Policy(),
		Approved:      approved,
		Gate:          s.backend.Gate(),
		InventoryPath: s.backend.InventoryPath(),
		PolicyPath:    s.backend.PolicyPath(),
		Now:           time.Now(),
	}
}

func (s *Server) render(w http.ResponseWriter, page string, data pageData) {
	tmpl, ok := s.pages[page]
	if !ok {
		http.Error(w, "unknown page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(w, "layout.html", data); err != nil {
		s.log.Warn("rendering page failed", "page", page, "error", err)
	}
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	s.render(w, "dashboard", s.data("Dashboard"))
}

func (s *Server) handleHardware(w http.ResponseWriter, r *http.Request) {
	s.render(w, "hardware", s.data("Hardware"))
}

func (s *Server) handleInventory(w http.ResponseWriter, r *http.Request) {
	data := s.data("Inventory")
	data.Flash = r.URL.Query().Get("msg")
	data.Error = r.URL.Query().Get("err")
	s.render(w, "inventory", data)
}

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	data := s.data("Groups & curves")
	data.Flash = r.URL.Query().Get("msg")
	data.Error = r.URL.Query().Get("err")
	s.render(w, "groups", data)
}

func (s *Server) handleReporting(w http.ResponseWriter, r *http.Request) {
	data := s.data("Reporting")
	data.Flash = r.URL.Query().Get("msg")
	data.Error = r.URL.Query().Get("err")
	s.render(w, "reporting", data)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	body, err := assets.ReadFile("static/" + trimPrefix(r.URL.Path, "/static/"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	io.WriteString(w, string(body))
}

func (s *Server) handleAPIState(w http.ResponseWriter, r *http.Request) {
	snap, ok := s.backend.Snapshot()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no tick has completed yet"})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleAPIInventory(w http.ResponseWriter, r *http.Request) {
	approved, err := s.backend.Approved()
	if err != nil {
		approved = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":     s.backend.InventoryPath(),
		"approved": approved,
		"gate":     s.backend.Gate(),
	})
}

func (s *Server) handleAPIPolicy(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.backend.Policy())
}

func (s *Server) handleAPIPutGroups(w http.ResponseWriter, r *http.Request) {
	var groups []model.Group
	if err := json.NewDecoder(r.Body).Decode(&groups); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	cfg := clonePolicy(s.backend.Policy())
	cfg.Groups = groups
	if err := s.backend.SavePolicy(cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *Server) handleAPIPutReporting(w http.ResponseWriter, r *http.Request) {
	var patch struct {
		Prometheus *model.Prometheus `json:"prometheus"`
		StatsD     *model.StatsD     `json:"statsd"`
		MQTT       *model.MQTT       `json:"mqtt"`
		Zabbix     *model.Zabbix     `json:"zabbix"`
	}
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	cfg := clonePolicy(s.backend.Policy())
	if patch.Prometheus != nil {
		cfg.Prometheus = *patch.Prometheus
	}
	if patch.StatsD != nil {
		cfg.StatsD = *patch.StatsD
	}
	if patch.MQTT != nil {
		cfg.MQTT = *patch.MQTT
	}
	if patch.Zabbix != nil {
		cfg.Zabbix = *patch.Zabbix
	}
	if err := s.backend.SavePolicy(cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *Server) handleAPIApprove(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	report, err := s.backend.Approve(ctx, "webui")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleAPIRescan(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	status, err := s.backend.Rescan(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleApproveForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirectWith(w, r, "/inventory", "", "could not parse form")
		return
	}
	if r.FormValue("confirm") != "yes" {
		redirectWith(w, r, "/inventory", "", "tick the confirmation box to adopt the new inventory")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	report, err := s.backend.Approve(ctx, "webui")
	if err != nil {
		redirectWith(w, r, "/inventory", "", "approval failed: "+err.Error())
		return
	}
	redirectWith(w, r, "/inventory", report.String(), "")
}

func (s *Server) handleRescanForm(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	if _, err := s.backend.Rescan(ctx); err != nil {
		redirectWith(w, r, "/inventory", "", "rescan failed: "+err.Error())
		return
	}
	redirectWith(w, r, "/inventory", "hardware re-probed", "")
}

func (s *Server) handleSaveGroupsForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirectWith(w, r, "/groups", "", "could not parse form")
		return
	}
	cfg := clonePolicy(s.backend.Policy())
	groups, err := parseGroupsForm(r)
	if err != nil {
		redirectWith(w, r, "/groups", "", err.Error())
		return
	}
	cfg.Groups = groups
	if err := s.backend.SavePolicy(cfg); err != nil {
		redirectWith(w, r, "/groups", "", err.Error())
		return
	}
	redirectWith(w, r, "/groups", "groups and curves saved", "")
}

func (s *Server) handleSaveReportingForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirectWith(w, r, "/reporting", "", "could not parse form")
		return
	}
	cfg := clonePolicy(s.backend.Policy())
	if err := applyReportingForm(r, cfg); err != nil {
		redirectWith(w, r, "/reporting", "", err.Error())
		return
	}
	if err := s.backend.SavePolicy(cfg); err != nil {
		redirectWith(w, r, "/reporting", "", err.Error())
		return
	}
	redirectWith(w, r, "/reporting", "reporting settings saved", "")
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(body)
}

func redirectWith(w http.ResponseWriter, r *http.Request, path, msg, errMsg string) {
	target := path
	switch {
	case errMsg != "":
		target += "?err=" + urlQueryEscape(errMsg)
	case msg != "":
		target += "?msg=" + urlQueryEscape(msg)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}
