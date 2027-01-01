package command

import (
	"slices"
	"strings"
	"testing"
)

func TestSaveIDShape(t *testing.T) {
	for id, ok := range map[string]bool{
		"": true, "12345678": true, "0b6f2c3e-9f0a-4b5e-8c1d-2f3a4b5c6d7e": true, strings.Repeat("a", 64): true,
		"1234567": false, strings.Repeat("a", 65): false, "../../etc/x": false, "12345678\n": false, "1234 5678": false,
	} {
		app := AppPayload{AppID: "a1", Config: []byte("{}")}
		if err := (SaveAppRequest{App: app, SaveID: id}).Validate(); (err == nil) != ok {
			t.Errorf("save_id %q: %v", id, err)
		}
		// In the list, an empty one is none either.
		after := []string{"12345678", id}
		if err := (SaveAppRequest{App: app, After: after}).Validate(); (err == nil) != (ok && id != "") {
			t.Errorf("after %q: %v", after, err)
		}
	}
	for n, ok := range map[int]bool{MaxSaveAfter: true, MaxSaveAfter + 1: false} {
		req := SaveAppRequest{App: AppPayload{AppID: "a1", Config: []byte("{}")}, After: slices.Repeat([]string{"12345678"}, n)}
		if err := req.Validate(); (err == nil) != ok {
			t.Errorf("%d earlier saves: %v", n, err)
		}
	}
}
