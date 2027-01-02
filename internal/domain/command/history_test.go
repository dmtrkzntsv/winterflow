package command

import "testing"

func TestHistoryRequestValidate(t *testing.T) {
	for name, c := range map[string]struct {
		in HistoryRequest
		ok bool
	}{
		"first page":               {HistoryRequest{Kind: HistoryMetrics, Since: 1, NotBefore: 1}, true},
		"later page":               {HistoryRequest{Kind: HistoryRuns, Through: 5, Cursor: "x"}, true},
		"no kind":                  {HistoryRequest{}, false},
		"another kind":             {HistoryRequest{Kind: "alerts"}, false},
		"negative since":           {HistoryRequest{Kind: HistoryRuns, Since: -1}, false},
		"not_before after 9999":    {HistoryRequest{Kind: HistoryRuns, NotBefore: maxHistoryTime + 1}, false},
		"cursor without through":   {HistoryRequest{Kind: HistoryRuns, Cursor: "x"}, false},
		"first page with an end":   {HistoryRequest{Kind: HistoryRuns, Through: 5}, false},
		"through that is negative": {HistoryRequest{Kind: HistoryRuns, Through: -5, Cursor: "x"}, false},
	} {
		if err := c.in.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHistoryListTraits(t *testing.T) {
	// It reads a database, which must not hold up the bridge, and a page that
	// lost its stream is asked for again.
	if !TypeHistoryList.OffBridge() || TypeHistoryList.Detached() || TypeHistoryList.OutlivesStream() {
		t.Error("history.list runs off the bridge and ends with its stream")
	}
}
