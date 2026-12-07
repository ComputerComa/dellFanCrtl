package telemetry

// Gauge is one numeric reading in a completed control tick.
type Gauge struct {
	Name  string
	Value float64
}
