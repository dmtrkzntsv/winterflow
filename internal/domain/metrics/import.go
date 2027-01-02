package metrics

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// ImportRow is one stored row of a server's own history, as its agent offers
// it: AppID "" is the server itself, Data the row's Values as JSON.
type ImportRow struct {
	AppID   string
	Tier    Tier
	Start   time.Time
	Samples int
	Data    json.RawMessage
}

// MaxImportData bounds one row's data, where it is offered and where it is
// stored. A row of a server with every sensor has a few kilobytes.
const MaxImportData = 64 << 10

// importMargin is how long before the end of its retention a row is no longer
// taken, so that an import never writes a row that pruning, maybe in another
// process, deletes at that moment: on Postgres the two could wait for each
// other. Nothing is lost: what is this old is about to go anyway, and its
// coarser rows are offered too.
const importMargin = 5 * time.Minute

// ErrRowExpired is Check's answer for a row that is no longer kept. It is
// ordinary: an agent prunes once an hour.
var ErrRowExpired = errors.New("older than its tier is kept")

// Check says why a row can't be stored at now; the errors name no content. An
// agent's clock may be ahead by what SampleTime allows its live samples.
func (r ImportRow) Check(now time.Time) error {
	switch {
	case !slices.Contains(Tiers, r.Tier):
		return errors.New("unknown tier")
	case !r.Start.Equal(r.Tier.BucketStart(r.Start)):
		return errors.New("misaligned start")
	case r.Start.Add(r.Tier.Duration()).After(now.Add(clockSkewLimit)):
		return errors.New("not over yet")
	case r.Start.Before(now.Add(importMargin - r.Tier.Retention())):
		return ErrRowExpired
	case r.Samples < 1 || r.Samples > int(r.Tier):
		// A count too high would win over every true one.
		return errors.New("impossible number of samples")
	}
	return CheckData(r.Data)
}

// CheckData is the part of Check that is about the row's data.
func CheckData(data json.RawMessage) error {
	if len(data) > MaxImportData {
		return errors.New("too large")
	}
	// A null would read as a 0 that nobody measured.
	var v map[string]*float64
	if !utf8.Valid(data) || json.Unmarshal(data, &v) != nil || len(v) == 0 {
		return errors.New("unreadable data")
	}
	fields := 0
	for k, x := range v {
		field, peak := strings.CutSuffix(k, MaxSuffix)
		if x == nil || !storable(field) {
			return errors.New("unreadable data")
		}
		if !peak {
			fields++
		}
	}
	if fields > maxFields || len(v) > 2*maxFields {
		return errors.New("too many fields")
	}
	return nil
}
