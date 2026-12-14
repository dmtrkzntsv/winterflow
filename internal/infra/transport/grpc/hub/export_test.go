package hub

import "time"

// SetDrainCheckEvery shortens how often h reads its drain flag (tests only).
func SetDrainCheckEvery(h *Hub, d time.Duration) { h.drainCheckEvery = d }

// SetInflightGrace overrides InflightGrace for h (tests only).
func SetInflightGrace(h *Hub, d time.Duration) { h.inflightGrace = d }
