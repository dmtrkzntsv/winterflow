package metrics

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"
)

var (
	importStart = time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	importNow   = importStart.Add(30 * time.Minute)
)

func minuteRow(data string) ImportRow {
	return ImportRow{Tier: Tier1, Start: importStart, Samples: 1, Data: json.RawMessage(data)}
}

// fields is a row's data with n fields of names of its own.
func fields(prefix string, n int) Values {
	v := Values{}
	for i := 0; i < n; i++ {
		v[fmt.Sprintf("%s%d", prefix, i)] = 0.1 + float64(i)
	}
	return v
}

func fullSamples() (ServerSample, AppSample) {
	s := ServerSample{
		CPU: f(1), MemUsed: 1, MemTotal: 1, SwapUsed: 1, SwapTotal: 1, Load1: 1, Load5: 1, Load15: 1,
		Disks: []Disk{{Mount: "/", Used: 1, Total: 2}}, DiskReadBps: f(1), DiskWriteBps: f(1), NetRxBps: f(1), NetTxBps: f(1),
		Temp: f(1), Temps: map[string]float64{}, DockerDF: &DockerDF{Images: 1, Volumes: 1, BuildCache: 1, Reclaimable: 1},
	}
	// The kernel sets no limit to a label but the 4 KiB of its file.
	for i := 0; i < 30; i++ {
		s.Temps[fmt.Sprintf("Sensor <%d> & \"co\"", i)] = 40
		s.Temps[fmt.Sprintf("A%d", i)+strings.Repeat("x", 4000)] = 41
	}
	return s, AppSample{AppID: "a", CPU: f(1), MemUsed: f(1), MemLimit: f(1), NetRxBps: f(1), NetTxBps: f(1), Disk: f(1), Image: f(1), ContainersUnavailable: true}
}

// What an agent stores from its own samples, at every tier, is taken, and a
// rollup of it loses nothing.
func TestCheckTakesEveryRowOfAnAgent(t *testing.T) {
	server, app := fullSamples()
	for name, v := range map[string]Values{"server": server.Values(), "app": app.Values()} {
		for k := range v {
			if !strings.HasPrefix(k, TempPrefix) && !knownFields[k] {
				t.Errorf("%s: %q is not among the known fields", name, k)
			}
		}
		b := Bucket{Start: importStart, Samples: 1, Data: v}
		rolled := Rollup(importStart, []Bucket{b, b})
		if len(rolled.Data) != 2*len(v) {
			t.Errorf("%s: %d fields of %d after a rollup, want each with its peak", name, len(rolled.Data), len(v))
		}
		for tier, values := range map[Tier]Values{Tier1: v, Tier10: rolled.Data} {
			data, err := json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			row := ImportRow{Tier: tier, Start: importStart, Samples: 1, Data: data}
			if err := row.Check(importNow); err != nil {
				t.Errorf("%s, tier %d: %v", name, tier, err)
			}
		}
	}
	sensors := 0
	for k := range server.Values() {
		if strings.HasPrefix(k, TempPrefix) {
			sensors++
		}
	}
	if sensors != maxSensors {
		t.Errorf("%d sensors kept, want %d: a label too long takes no place", sensors, maxSensors)
	}
}

func TestCheckRefusesFields(t *testing.T) {
	encode := func(v Values) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	both := fields("new_", maxFields)
	for k, x := range maps.Clone(both) {
		both[k+MaxSuffix] = x
	}
	if err := minuteRow(encode(both)).Check(importNow); err != nil {
		t.Errorf("as many fields as fit, each with its peak: %v", err)
	}
	peaks := Values{}
	for k := range fields("new_", 2*maxFields+1) {
		peaks[k+MaxSuffix] = 1
	}
	for name, data := range map[string]string{
		"too many fields":          encode(fields("new_", maxFields+1)),
		"too many peaks":           encode(peaks),
		"a long name":              encode(Values{strings.Repeat("n", maxFieldName+1): 1}),
		"a name long once encoded": encode(Values{strings.Repeat("<", maxFieldName/2): 1}),
		"a long peak's name":       encode(Values{strings.Repeat("n", maxFieldName+1) + MaxSuffix: 1}),
		"the chart's time":         `{"cpu":1,"t":5}`,
		"the peak of it":           `{"cpu":1,"t_max":5}`,
		"no name":                  `{"":1}`,
		"null":                     `{"cpu":null,"mem_used":1}`,
	} {
		if err := minuteRow(data).Check(importNow); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
}

// A row is refused some minutes before pruning can delete it.
func TestCheckRefusesRowsAboutToBePruned(t *testing.T) {
	row := minuteRow(`{"cpu":1}`)
	if err := row.Check(importStart.Add(Tier1.Retention() - importMargin)); err != nil {
		t.Errorf("with the margin left: %v", err)
	}
	for _, age := range []time.Duration{Tier1.Retention() - importMargin + time.Second, Tier1.Retention(), 3 * Tier1.Retention()} {
		if err := row.Check(importStart.Add(age)); !errors.Is(err, ErrRowExpired) {
			t.Errorf("a minute %v old: %v, want ErrRowExpired", age, err)
		}
	}
}

// Rows that share no field don't add up to an ever larger one. What is known
// stays, and what is left out doesn't depend on the order of the rows.
func TestRollupBoundsTheFields(t *testing.T) {
	var rows []Bucket
	for i := 0; i < 20; i++ {
		v := fields(fmt.Sprintf("%02d_%s", i, strings.Repeat("n", maxFieldName-10)), maxFields-2)
		v["cpu"], v[TempPrefix+"Core 0"] = 5, 40
		rows = append(rows, Bucket{Start: importStart, Samples: 1, Data: v})
	}
	rows[3].Data[strings.Repeat("z", 5000)] = 1
	rows[4].Data["unavailable"] = 1
	b := Rollup(importStart, rows)
	if len(b.Data) != 2*maxFields || b.Samples != 20 {
		t.Fatalf("%d fields of %d samples, want %d of 20", len(b.Data), b.Samples, 2*maxFields)
	}
	if b.Data["cpu"] != 5 || b.Data["unavailable"] != 0.05 || b.Data[TempPrefix+"Core 0_max"] != 40 {
		t.Errorf("a known field is gone")
	}
	data, err := json.Marshal(b.Data)
	if err != nil {
		t.Fatal(err)
	}
	// It must pass as a server's row once more.
	row := ImportRow{Tier: Tier20, Start: importStart, Samples: 20, Data: data}
	if err := row.Check(importNow); err != nil {
		t.Errorf("the merged row of %d bytes: %v", len(data), err)
	}
	rows[0], rows[19] = rows[19], rows[0]
	if again := Rollup(importStart, rows); !maps.Equal(again.Data, b.Data) {
		t.Error("another order of the rows leaves out other fields")
	}
}
