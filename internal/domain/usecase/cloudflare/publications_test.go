package cloudflare

import (
	"reflect"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

func TestPublicationStatus(t *testing.T) {
	type in struct {
		conn *model.CloudflareConnection
		h    model.CloudflareHostname
		t    model.CloudflareTunnel
		st   command.TunnelState
	}
	conn := func(state model.CloudflareConnState) func(*in) {
		return func(i *in) { i.conn = &model.CloudflareConnection{State: state, Error: "refused"} }
	}
	noConn := func(i *in) { i.conn = nil }
	state := func(s model.HostnameState, text string) func(*in) {
		return func(i *in) { i.h.State, i.h.Error = s, text }
	}
	removing := func(i *in) { i.h.Removing = true }
	noPort := func(i *in) { i.h.Port = 0 }
	passFailed := func(i *in) { i.t.Error = "the pass failed" }
	connector := func(container string, connections int, text string) func(*in) {
		return func(i *in) { i.st.Container, i.st.Connections, i.st.Error = container, connections, text }
	}
	const noConnection = "it runs, but has no connection"

	for _, tc := range []struct {
		name   string
		change []func(*in)
		status PublicationStatus
		text   string
	}{
		{"live", nil, StatusLive, ""},
		{"live, an old failure", []func(*in){passFailed}, StatusLive, ""},
		{"live, token refused", []func(*in){conn(model.CloudflareConnUnauthorized)}, StatusLive, ""},
		{"live until it is taken down", []func(*in){conn(model.CloudflareConnDisconnecting)}, StatusLive, ""},
		{"no connection", []func(*in){noConn}, StatusDisconnected, ""},
		{"no connection, conflict before", []func(*in){noConn, state(model.HostnameConflict, "")}, StatusDisconnected, ""},
		{"taken down", []func(*in){conn(model.CloudflareConnDisconnecting), state(model.HostnamePending, "")}, StatusDisconnected, ""},
		{"removing", []func(*in){removing}, StatusRemoving, ""},
		{"removing wins", []func(*in){removing, noConn, state(model.HostnameConflict, "")}, StatusRemoving, ""},
		{"removing is stuck", []func(*in){removing, passFailed}, StatusRemoving, "the pass failed"},
		{"conflict", []func(*in){state(model.HostnameConflict, ""), noPort}, StatusConflict, ""},
		{"error", []func(*in){state(model.HostnameError, "no such zone"), noPort}, StatusError, "no such zone"},
		{"no port", []func(*in){noPort}, StatusPublishing, ""},
		{"no record", []func(*in){state(model.HostnamePending, "")}, StatusPublishing, ""},
		{"no record, why", []func(*in){state(model.HostnamePending, ""), passFailed}, StatusPublishing, "the pass failed"},
		{"another tunnel", []func(*in){func(i *in) { i.st.TunnelID, i.st.Error = "t0", "old" }}, StatusConnecting, ""},
		{"no tunnel", []func(*in){func(i *in) { i.st.TunnelID, i.t.TunnelID = "", "" }}, StatusConnecting, ""},
		{"never reported", []func(*in){func(i *in) { i.st = command.TunnelState{} }}, StatusConnecting, ""},
		{"no connection to Cloudflare", []func(*in){connector(command.TunnelContainerRunning, 0, noConnection)}, StatusConnecting, noConnection},
		{"container failed", []func(*in){connector(command.TunnelContainerFailed, 0, "no such image")}, StatusConnecting, "no such image"},
		{"container failed, no text", []func(*in){connector(command.TunnelContainerFailed, 0, "")}, StatusConnecting, "The Cloudflare Tunnel connector does not run on the server."},
		{"lost its token", []func(*in){connector(command.TunnelContainerUnmanaged, 4, "")}, StatusConnecting, ""},
		{"not served yet", []func(*in){func(i *in) { i.st.Serving = []string{shop} }}, StatusConnecting, ""},
	} {
		i := in{
			h:  model.CloudflareHostname{Hostname: blog, Port: 20001, State: model.HostnameActive},
			t:  model.CloudflareTunnel{TunnelID: "t1"},
			st: command.TunnelState{TunnelID: "t1", Container: command.TunnelContainerRunning, Connections: 2, Serving: []string{shop, "Blog.example.com"}},
		}
		conn(model.CloudflareConnActive)(&i)
		for _, change := range tc.change {
			change(&i)
		}
		if status, text := statusOf(i.conn, i.h, i.t, i.st); status != tc.status || text != tc.text {
			t.Errorf("%s: %s %q, want %s %q", tc.name, status, text, tc.status, tc.text)
		}
	}
}

func TestPublications(t *testing.T) {
	e := newEnv(t)
	v, err := e.uc.Publications(e.ctx(), org1, srv1, "")
	e.must(err)
	if got, want := asJSON(t, v), `{"connected":false,"publications":[],"connector":{"container":"none","connections":0,"error":""}}`; got != want {
		t.Fatalf("nothing = %s", got)
	}

	zoneID := e.connect()
	other := "00000000-0000-7000-8000-00000000eeee"
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, other, []string{shop}))
	record := model.DNSRecord{ID: "r1", Type: "A", Name: shop, Content: "203.0.113.7"}
	st := running(1, "t1", command.TunnelContainerRunning)
	st.Connections, st.Serving = 4, []string{blog}
	e.uc.OnState(e.ctx(), srv1, st)
	e.idle()
	e.made(srv1, "t1",
		model.CloudflareHostname{Hostname: blog, ZoneID: zoneID, CreateID: "c", RecordID: "r", State: model.HostnameActive},
		model.CloudflareHostname{Hostname: shop, ZoneID: zoneID, State: model.HostnameConflict, Conflict: []model.DNSRecord{record}})

	v, err = e.uc.Publications(e.ctx(), org1, srv1, "")
	e.must(err)
	want := PublicationsView{Connected: true, Connector: ConnectorView{Container: "running", Connections: 4}, Publications: []Publication{
		{Hostname: blog, AppID: appA, ServerID: srv1, Status: StatusLive, Conflict: []model.DNSRecord{}},
		{Hostname: shop, AppID: other, ServerID: srv1, Status: StatusConflict, Conflict: []model.DNSRecord{record}, Releasable: true},
	}}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("publications = %+v", v)
	}
	if v, err = e.uc.Publications(e.ctx(), org1, srv1, appA); err != nil || len(v.Publications) != 1 || v.Publications[0].AppID != appA {
		t.Fatalf("one app's = %+v, %v", v, err)
	}
}
