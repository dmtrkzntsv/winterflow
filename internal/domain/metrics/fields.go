package metrics

import (
	"encoding/json"
	"slices"
	"strings"
)

// A stored row has at most maxFields fields, each with its peak, and a name of
// at most maxFieldName bytes as JSON has it: below maxImportData in all. A
// server has about 40 fields, 16 of them sensors; the rest is for newer
// agents.
const (
	maxFields    = 128
	maxFieldName = 128
)

// knownFields are the names that Values makes, without the sensors'.
var knownFields = map[string]bool{
	"cpu": true, "mem_used": true, "mem_total": true, "mem_limit": true, "swap_used": true, "swap_total": true,
	"load1": true, "load5": true, "load15": true, "disk_used": true, "disk_total": true, "disk_pct": true,
	"disk_read_bps": true, "disk_write_bps": true, "net_rx_bps": true, "net_tx_bps": true, "temp": true,
	"docker_images": true, "docker_volumes": true, "docker_build_cache": true, "docker_reclaimable": true,
	"disk": true, "image": true, UnavailableField: true,
}

// storable reports whether a field (without MaxSuffix) can be in a row. "t" is
// the time of a chart point.
func storable(field string) bool {
	if field == "" || field == "t" || len(field) > maxFieldName {
		return false
	}
	name, err := json.Marshal(field)
	return err == nil && len(name)-2 <= maxFieldName
}

// keptFields is which of the fields of merged rows their row gets: all of
// them, unless there are more than fit. Then the known ones come first, the
// sensors next, and the others by name.
func keptFields[T any](fields map[string]T) []string {
	kept := make([]string, 0, len(fields))
	for k := range fields {
		if storable(k) {
			kept = append(kept, k)
		}
	}
	if len(kept) <= maxFields {
		return kept
	}
	rank := func(k string) int {
		switch {
		case knownFields[k]:
			return 0
		case strings.HasPrefix(k, TempPrefix):
			return 1
		}
		return 2
	}
	slices.SortFunc(kept, func(a, b string) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	return kept[:maxFields]
}
