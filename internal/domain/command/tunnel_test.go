package command

import (
	"encoding/json"
	"testing"
)

func TestTunnelSetRouting(t *testing.T) {
	if !TypeTunnelSet.OffBridge() || !TypeTunnelSet.OutlivesStream() || TypeTunnelSet.Detached() {
		t.Errorf("tunnel.set: OffBridge=%v OutlivesStream=%v Detached=%v, want true true false",
			TypeTunnelSet.OffBridge(), TypeTunnelSet.OutlivesStream(), TypeTunnelSet.Detached())
	}
}

func TestTunnelAckBefore(t *testing.T) {
	for name, tc := range map[string]struct {
		a, b TunnelAck
		want bool
	}{
		"older epoch, higher seq": {TunnelAck{1, 9}, TunnelAck{2, 1}, true},
		"newer epoch, lower seq":  {TunnelAck{2, 1}, TunnelAck{1, 9}, false},
		"older seq":               {TunnelAck{2, 1}, TunnelAck{2, 2}, true},
		"newer seq":               {TunnelAck{2, 2}, TunnelAck{2, 1}, false},
		"equal":                   {TunnelAck{2, 2}, TunnelAck{2, 2}, false},
	} {
		if got := tc.a.Before(tc.b); got != tc.want {
			t.Errorf("%s: Before = %v, want %v", name, got, tc.want)
		}
	}
}

func TestTunnelWireKeys(t *testing.T) {
	for want, v := range map[string]any{
		`{"ack":{"epoch":1,"seq":2}}`:                                          TunnelSetRequest{Ack: TunnelAck{Epoch: 1, Seq: 2}},
		`{"tunnel_id":"t","token":"c","ack":{"epoch":0,"seq":0},"remove":"o"}`: TunnelSetRequest{TunnelID: "t", Token: "c", Remove: "o"},
		`{"app_id":"a","routes":[]}`:                                           TunnelApp{AppID: "a"},
		`{"app_id":"a","routes":[{"hostname":"a.example.com","port":20000}]}`:  TunnelApp{AppID: "a", Routes: []TunnelRoute{{Hostname: "a.example.com", Port: 20000}}},
		`{"epoch":1,"seq":2,"apps":[{"app_id":"a","routes":[]}],"held":[20000],"tunnel_id":"t","container":"running","connections":4,"serving":["a.example.com"],"error":""}`: TunnelState{
			Epoch: 1, Seq: 2, Apps: []TunnelApp{{AppID: "a"}}, Held: []int{20000}, TunnelID: "t",
			Container: TunnelContainerRunning, Connections: 4, Serving: []string{"a.example.com"},
		},
	} {
		got, err := json.Marshal(v)
		if err != nil || string(got) != want {
			t.Errorf("Marshal(%#v) = %s, %v; want %s", v, got, err, want)
		}
	}
}
