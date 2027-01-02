package metrics

import (
	"encoding/json"
	"errors"
	"slices"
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
	case r.Start.Before(now.Add(-r.Tier.Retention())):
		return errors.New("older than its tier is kept")
	case r.Samples < 1 || r.Samples > int(r.Tier):
		// A count too high would win over every true one.
		return errors.New("impossible number of samples")
	case len(r.Data) > MaxImportData:
		return errors.New("too large")
	}
	var v Values
	if !utf8.Valid(r.Data) || json.Unmarshal(r.Data, &v) != nil || len(v) == 0 {
		return errors.New("unreadable data")
	}
	return nil
}
