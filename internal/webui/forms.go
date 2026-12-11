package webui

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"dellfanctl/internal/model"
)

func trimPrefix(s, prefix string) string { return strings.TrimPrefix(s, prefix) }

func urlQueryEscape(s string) string { return url.QueryEscape(s) }

func joinStrings(items []string, sep string) string { return strings.Join(items, sep) }

func joinClasses(items []model.SensorClass) string {
	parts := make([]string, 0, len(items))
	for _, c := range items {
		parts = append(parts, string(c))
	}
	return strings.Join(parts, ", ")
}

// curveText renders curve points one per line as "temp,pct", which is what
// the group editor textarea expects.
func curveText(points []model.CurvePoint) string {
	lines := make([]string, 0, len(points))
	for _, p := range points {
		lines = append(lines, fmt.Sprintf("%g,%g", p.TempC, p.FanPct))
	}
	return strings.Join(lines, "\n")
}

func clonePolicy(cfg *model.Config) *model.Config {
	if cfg == nil {
		return nil
	}
	out := *cfg
	out.Sensors = append([]model.Sensor(nil), cfg.Sensors...)
	out.Groups = make([]model.Group, len(cfg.Groups))
	for i, g := range cfg.Groups {
		clone := g
		clone.Classes = append([]model.SensorClass(nil), g.Classes...)
		clone.SensorIDs = append([]string(nil), g.SensorIDs...)
		clone.Curve = append([]model.CurvePoint(nil), g.Curve...)
		out.Groups[i] = clone
	}
	out.SensorOverrides = append([]model.SensorOverride(nil), cfg.SensorOverrides...)
	return &out
}

// parseGroupsForm reads the indexed group fields the editor renders.
func parseGroupsForm(r *http.Request) ([]model.Group, error) {
	count, err := strconv.Atoi(r.FormValue("group.count"))
	if err != nil || count < 0 {
		return nil, fmt.Errorf("group.count missing or invalid")
	}
	groups := make([]model.Group, 0, count)
	for i := 0; i < count; i++ {
		prefix := fmt.Sprintf("group.%d.", i)
		name := strings.TrimSpace(r.FormValue(prefix + "name"))
		if name == "" {
			continue // the trailing "new group" card
		}
		classes, err := parseClasses(r.FormValue(prefix + "classes"))
		if err != nil {
			return nil, fmt.Errorf("group %q: %w", name, err)
		}
		curve, err := parseCurve(r.FormValue(prefix + "curve"))
		if err != nil {
			return nil, fmt.Errorf("group %q: %w", name, err)
		}
		aggregation := model.AggregationMode(r.FormValue(prefix + "aggregation"))
		groups = append(groups, model.Group{
			Name:        name,
			Classes:     classes,
			Match:       strings.TrimSpace(r.FormValue(prefix + "match")),
			SensorIDs:   splitList(r.FormValue(prefix + "sensor_ids")),
			Aggregation: aggregation,
			Curve:       curve,
			Enabled:     r.FormValue(prefix+"enabled") == "on",
		})
	}
	return groups, nil
}

func parseClasses(raw string) ([]model.SensorClass, error) {
	var out []model.SensorClass
	for _, part := range splitList(raw) {
		class := model.SensorClass(part)
		if !model.ValidClass(class) {
			return nil, fmt.Errorf("unknown sensor class %q", part)
		}
		out = append(out, class)
	}
	return out, nil
}

func splitList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ' ' || r == '\t' || r == ';'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if trimmed := strings.TrimSpace(f); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseCurve(raw string) ([]model.CurvePoint, error) {
	var points []model.CurvePoint
	for _, line := range strings.Split(raw, "\n") {
		fields := splitList(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("curve line %q must be 'temp_c,fan_pct'", strings.TrimSpace(line))
		}
		temp, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return nil, fmt.Errorf("curve temperature %q is not a number", fields[0])
		}
		pct, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			return nil, fmt.Errorf("curve fan percent %q is not a number", fields[1])
		}
		if pct < 0 || pct > 100 {
			return nil, fmt.Errorf("curve fan percent %v must be within 0-100", pct)
		}
		points = append(points, model.CurvePoint{TempC: temp, FanPct: pct})
	}
	if len(points) == 0 {
		return nil, fmt.Errorf("curve needs at least one point")
	}
	sort.Slice(points, func(i, j int) bool { return points[i].TempC < points[j].TempC })
	return points, nil
}

// applyReportingForm copies the reporting page's fields onto cfg.
func applyReportingForm(r *http.Request, cfg *model.Config) error {
	cfg.Prometheus.Enabled = r.FormValue("prometheus.enabled") == "on"
	cfg.Prometheus.ListenAddr = strings.TrimSpace(r.FormValue("prometheus.listen_addr"))

	cfg.StatsD.Enabled = r.FormValue("statsd.enabled") == "on"
	cfg.StatsD.Addr = strings.TrimSpace(r.FormValue("statsd.addr"))
	cfg.StatsD.Prefix = strings.TrimSpace(r.FormValue("statsd.prefix"))

	cfg.MQTT.Enabled = r.FormValue("mqtt.enabled") == "on"
	cfg.MQTT.Broker = strings.TrimSpace(r.FormValue("mqtt.broker"))
	cfg.MQTT.Port = formInt(r, "mqtt.port", cfg.MQTT.Port)
	cfg.MQTT.ClientID = strings.TrimSpace(r.FormValue("mqtt.client_id"))
	cfg.MQTT.Username = r.FormValue("mqtt.username")
	if password := r.FormValue("mqtt.password"); password != "" {
		cfg.MQTT.Password = password
	}
	cfg.MQTT.NodeID = strings.TrimSpace(r.FormValue("mqtt.node_id"))
	cfg.MQTT.TopicPrefix = strings.TrimSpace(r.FormValue("mqtt.topic_prefix"))
	cfg.MQTT.HADiscovery = r.FormValue("mqtt.ha_discovery") == "on"
	cfg.MQTT.DiscoveryPrefix = strings.TrimSpace(r.FormValue("mqtt.discovery_prefix"))
	cfg.MQTT.Retain = r.FormValue("mqtt.retain") == "on"
	if d, err := formDuration(r, "mqtt.publish_interval"); err != nil {
		return err
	} else {
		cfg.MQTT.PublishInterval = d
	}

	cfg.Zabbix.Enabled = r.FormValue("zabbix.enabled") == "on"
	cfg.Zabbix.Server = strings.TrimSpace(r.FormValue("zabbix.server"))
	cfg.Zabbix.Port = formInt(r, "zabbix.port", cfg.Zabbix.Port)
	cfg.Zabbix.Host = strings.TrimSpace(r.FormValue("zabbix.host"))
	cfg.Zabbix.KeyPrefix = strings.TrimSpace(r.FormValue("zabbix.key_prefix"))
	cfg.Zabbix.DiscoveryKey = strings.TrimSpace(r.FormValue("zabbix.discovery_key"))
	cfg.Zabbix.GroupDiscoveryKey = strings.TrimSpace(r.FormValue("zabbix.group_discovery_key"))
	cfg.Zabbix.SendDiscovery = r.FormValue("zabbix.send_discovery") == "on"
	if d, err := formDuration(r, "zabbix.publish_interval"); err != nil {
		return err
	} else {
		cfg.Zabbix.PublishInterval = d
	}
	return nil
}

func formInt(r *http.Request, key string, fallback int) int {
	raw := strings.TrimSpace(r.FormValue(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

func formDuration(r *http.Request, key string) (model.Duration, error) {
	raw := strings.TrimSpace(r.FormValue(key))
	if raw == "" {
		return 0, nil
	}
	var d model.Duration
	if err := d.UnmarshalYAML(func(v any) error {
		s, ok := v.(*string)
		if !ok {
			return fmt.Errorf("expected string")
		}
		*s = raw
		return nil
	}); err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}
