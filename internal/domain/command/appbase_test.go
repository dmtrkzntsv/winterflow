package command

import (
	"strings"
	"testing"
)

func TestSaveIDShape(t *testing.T) {
	for id, ok := range map[string]bool{
		"": true, "12345678": true, "0b6f2c3e-9f0a-4b5e-8c1d-2f3a4b5c6d7e": true, strings.Repeat("a", 64): true,
		"1234567": false, strings.Repeat("a", 65): false, "../../etc/x": false, "12345678\n": false, "1234 5678": false,
	} {
		app := AppPayload{AppID: "a1", Config: []byte("{}")}
		for field, req := range map[string]SaveAppRequest{"save_id": {App: app, SaveID: id}, "after": {App: app, After: id}} {
			if err := req.Validate(); (err == nil) != ok {
				t.Errorf("%s %q: %v", field, id, err)
			}
		}
	}
}
