package cloudflare

import (
	"reflect"
	"testing"
	"time"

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
	refused := conn(model.CloudflareConnUnauthorized)
	disconnecting := conn(model.CloudflareConnDisconnecting)
	state := func(s model.HostnameState, text string) func(*in) {
		return func(i *in) { i.h.State, i.h.Error = s, text }
	}
	pending := state(model.HostnamePending, "")
	agreed := func(i *in) {
		i.h.State, i.h.Replace = model.HostnameConflict, []model.DNSRecord{{ID: "theirs"}}
	}
	removing := func(i *in) { i.h.Removing = true }
	made := func(i *in) { i.h.RecordID = "r1" }
	noPort := func(i *in) { i.h.Port = 0 }
	passFailed := func(i *in) { i.t.Error = "the pass failed" }
	connector := func(container string, connections int, text string) func(*in) {
		return func(i *in) { i.st.Container, i.st.Connections, i.st.Error = container, connections, text }
	}
	starting := connector(command.TunnelContainerStarting, 0, "")
	reported := func(ago time.Duration) func(*in) {
		return func(i *in) { at := t0.Add(-ago); i.t.ReportedAt = &at }
	}
	silent := reported(offlineAfter + time.Second)
	never := func(i *in) { i.t.ReportedAt, i.t.TunnelID, i.st = nil, "", command.TunnelState{} }
	const noConnection = "it runs, but has no connection"

	for _, tc := range []struct {
		name   string
		change []func(*in)
		status PublicationStatus
		text   string
	}{
		{"live", nil, StatusLive, ""},
		{"live, an old failure", []func(*in){passFailed}, StatusLive, ""},
		{"live, token refused", []func(*in){refused}, StatusLive, ""},
		{"live until it is taken down", []func(*in){disconnecting}, StatusLive, ""},

		{"pending, active", []func(*in){pending}, StatusPublishing, ""},
		{"pending, active, why", []func(*in){pending, passFailed}, StatusPublishing, "the pass failed"},
		{"pending, token refused", []func(*in){pending, refused}, StatusError, errTokenGone},
		{"pending, token refused, an old failure", []func(*in){pending, refused, passFailed}, StatusError, errTokenGone},
		{"pending, disconnecting", []func(*in){pending, disconnecting}, StatusDisconnected, ""},
		{"pending, no connection", []func(*in){pending, noConn}, StatusDisconnected, ""},
		{"no port, active", []func(*in){noPort}, StatusPublishing, ""},
		{"no port, token refused", []func(*in){noPort, refused}, StatusError, errTokenGone},
		{"no port, disconnecting", []func(*in){noPort, disconnecting}, StatusDisconnected, ""},
		{"no port, no connection", []func(*in){noPort, noConn}, StatusDisconnected, ""},
		{"no port yet, first report due", []func(*in){noPort, pending, never}, StatusPublishing, ""},

		{"connecting, active", []func(*in){starting}, StatusConnecting, ""},
		// The connector has what it needs and may still come up by itself.
		{"connecting, token refused", []func(*in){starting, refused}, StatusConnecting, errTokenGone},
		{"connecting, token refused, connector's own trouble", []func(*in){connector(command.TunnelContainerRunning, 0, noConnection), refused}, StatusConnecting, errTokenGone},
		{"connector never sent, token refused", []func(*in){func(i *in) { i.st.TunnelID = "" }, refused}, StatusError, errTokenGone},
		{"connector lost its token, token refused", []func(*in){connector(command.TunnelContainerUnmanaged, 4, ""), refused}, StatusError, errTokenGone},
		{"connector failed, token refused", []func(*in){connector(command.TunnelContainerFailed, 0, ""), refused}, StatusError, errTokenGone},
		{"connecting, disconnecting", []func(*in){starting, disconnecting}, StatusDisconnected, ""},

		{"conflict", []func(*in){state(model.HostnameConflict, ""), noPort}, StatusConflict, ""},
		{"conflict, token refused", []func(*in){state(model.HostnameConflict, ""), refused}, StatusConflict, errTokenGone},
		{"conflict, no connection", []func(*in){noConn, state(model.HostnameConflict, "")}, StatusDisconnected, ""},
		{"conflict, agreed to replace", []func(*in){agreed}, StatusPublishing, ""},
		{"conflict, agreed to replace, why", []func(*in){agreed, passFailed}, StatusPublishing, "the pass failed"},
		{"conflict, agreed to replace, offline", []func(*in){agreed, silent}, StatusPublishing, ""},
		{"conflict, agreed to replace, token refused", []func(*in){agreed, refused}, StatusConflict, errTokenGone},
		{"conflict, agreed to replace, disconnecting", []func(*in){agreed, disconnecting}, StatusConflict, ""},
		{"error", []func(*in){state(model.HostnameError, "no such zone"), noPort}, StatusError, "no such zone"},
		{"error, token refused", []func(*in){state(model.HostnameError, "no such zone"), refused}, StatusError, errTokenGone},

		{"removing", []func(*in){removing}, StatusRemoving, ""},
		{"removing wins", []func(*in){removing, noConn, state(model.HostnameConflict, "")}, StatusRemoving, ""},
		{"removing is stuck", []func(*in){removing, passFailed}, StatusRemoving, "the pass failed"},
		{"removing, token refused", []func(*in){removing, made, refused}, StatusRemoving, errTokenGone},
		{"removing, token refused, nothing made", []func(*in){removing, refused}, StatusRemoving, ""},

		{"another tunnel", []func(*in){func(i *in) { i.st.TunnelID, i.st.Error = "t0", "old" }}, StatusConnecting, ""},
		{"no tunnel", []func(*in){func(i *in) { i.st.TunnelID, i.t.TunnelID = "", "" }}, StatusConnecting, ""},
		{"never reported", []func(*in){never}, StatusConnecting, ""},
		{"no connection to Cloudflare", []func(*in){connector(command.TunnelContainerRunning, 0, noConnection)}, StatusConnecting, noConnection},
		{"container failed", []func(*in){connector(command.TunnelContainerFailed, 0, "no such image")}, StatusConnecting, "no such image"},
		{"container failed, no text", []func(*in){connector(command.TunnelContainerFailed, 0, "")}, StatusConnecting, "The Cloudflare Tunnel connector does not run on the server."},
		{"lost its token", []func(*in){connector(command.TunnelContainerUnmanaged, 4, "")}, StatusConnecting, ""},
		{"not served yet", []func(*in){func(i *in) { i.st.Serving = []string{shop} }}, StatusConnecting, ""},

		{"last report 3 minutes old", []func(*in){reported(3 * time.Minute)}, StatusLive, ""},
		{"last report older", []func(*in){reported(3*time.Minute + time.Second)}, StatusOffline, ""},
		{"offline, pending", []func(*in){silent, pending}, StatusOffline, ""},
		{"offline, connecting", []func(*in){silent, connector(command.TunnelContainerFailed, 0, "no such image")}, StatusOffline, ""},
		{"offline, token refused", []func(*in){silent, refused}, StatusOffline, ""},
		{"offline, pending, token refused", []func(*in){silent, pending, refused}, StatusError, errTokenGone},
		{"offline, removing", []func(*in){silent, removing}, StatusRemoving, ""},
		{"offline, error", []func(*in){silent, state(model.HostnameError, "no such zone")}, StatusError, "no such zone"},
		{"offline, conflict", []func(*in){silent, state(model.HostnameConflict, "")}, StatusConflict, ""},
		{"offline, no connection", []func(*in){silent, noConn}, StatusDisconnected, ""},
	} {
		i := in{
			h:  model.CloudflareHostname{Hostname: blog, Port: 20001, State: model.HostnameActive},
			t:  model.CloudflareTunnel{TunnelID: "t1"},
			st: command.TunnelState{TunnelID: "t1", Container: command.TunnelContainerRunning, Connections: 2, Serving: []string{shop, "Blog.example.com"}},
		}
		conn(model.CloudflareConnActive)(&i)
		reported(time.Minute)(&i)
		for _, change := range tc.change {
			change(&i)
		}
		if status, text := statusOf(i.conn, i.h, i.t, i.st, t0); status != tc.status || text != tc.text {
			t.Errorf("%s: %s %q, want %s %q", tc.name, status, text, tc.status, tc.text)
		}
	}
	refusedWith(t, model.Rejected(errTokenGone), "Connect the account again in Settings, Cloudflare")
}

// A server that went silent stops reading live, and its pages hear of it when
// it is back, though its report says what the last one said.
func TestOfflineAndBack(t *testing.T) {
	e := newEnv(t)
	zoneID := e.connect()
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	st := running(1, "t1", command.TunnelContainerRunning)
	st.Connections, st.Serving = 4, []string{blog}
	e.uc.OnState(e.ctx(), srv1, st)
	e.idle()
	e.made(srv1, "t1", model.CloudflareHostname{Hostname: blog, ZoneID: zoneID, CreateID: "c", RecordID: "r", State: model.HostnameActive})
	status := func(want PublicationStatus) {
		t.Helper()
		v, err := e.uc.Publications(e.ctx(), org1, srv1, "")
		e.must(err)
		c, err := e.uc.Connection(e.ctx(), org1)
		e.must(err)
		if len(v.Publications) != 1 || v.Publications[0].Status != want || c.Publications[0].Status != want {
			t.Errorf("publications = %+v and %+v, want %s", v.Publications, c.Publications, want)
		}
	}
	again := func() []string {
		t.Helper()
		st.Seq++
		e.out.takeEvents()
		e.uc.OnState(e.ctx(), srv1, st)
		return e.out.takeEvents()
	}
	status(StatusLive)
	e.pass(3 * time.Minute)
	status(StatusLive)
	if got := again(); len(got) != 0 {
		t.Errorf("events = %q", got)
	}
	e.pass(3*time.Minute + time.Second)
	status(StatusOffline)
	if got := again(); len(got) != 1 {
		t.Errorf("events when it is back = %q", got)
	}
	status(StatusLive)
}

// An agent that was downgraded is connected, but sends no reports.
func TestSilentAgentWithoutTunnelFeature(t *testing.T) {
	e := newEnv(t)
	zoneID := e.connect()
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog, shop, "gone.example.com"}))
	st := running(1, "t1", command.TunnelContainerRunning)
	st.Connections, st.Serving = 4, []string{blog}
	e.uc.OnState(e.ctx(), srv1, st)
	e.idle()
	e.made(srv1, "t1", model.CloudflareHostname{Hostname: blog, ZoneID: zoneID, CreateID: "c", RecordID: "r", State: model.HostnameActive})
	if ok, err := e.repo.MarkRemoving(e.ctx(), org1, "gone.example.com"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	const update = "The server's agent is too old to publish through Cloudflare. Update the agent, then try again."
	want := func(live, pending PublicationStatus, text string) {
		t.Helper()
		v, err := e.uc.Publications(e.ctx(), org1, srv1, "")
		e.must(err)
		c, err := e.uc.Connection(e.ctx(), org1)
		e.must(err)
		for _, list := range [][]Publication{v.Publications, c.Publications} { // blog, gone, shop
			if len(list) != 3 || list[0].Status != live || list[0].Error != text || list[2].Status != pending || list[2].Error != text ||
				list[1].Status != StatusRemoving {
				t.Errorf("publications = %+v, want %s and %s %q", list, live, pending, text)
			}
		}
	}
	e.features.off = true
	want(StatusLive, StatusPublishing, "") // it reported a moment ago
	e.pass(offlineAfter + time.Second)
	want(StatusError, StatusError, update)
	e.features.off = false
	want(StatusOffline, StatusOffline, "")
}

func TestPublicationsCarryConnectionState(t *testing.T) {
	e := newEnv(t)
	state := func() string {
		t.Helper()
		v, err := e.uc.Publications(e.ctx(), org1, srv1, "")
		e.must(err)
		return string(v.State)
	}
	if got := state(); got != "" {
		t.Errorf("not connected: %q", got)
	}
	e.connect()
	if _, err := e.repo.SetConnectionState(e.ctx(), org1, e.conn().TokenEncrypted, model.CloudflareConnUnauthorized, "x"); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "unauthorized" {
		t.Errorf("state = %q", got)
	}
}

func TestPublications(t *testing.T) {
	e := newEnv(t)
	v, err := e.uc.Publications(e.ctx(), org1, srv1, "")
	e.must(err)
	if got, want := asJSON(t, v), `{"connected":false,"state":"","publications":[],"connector":{"container":"none","connections":0,"error":""}}`; got != want {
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
	want := PublicationsView{Connected: true, State: model.CloudflareConnActive, Connector: ConnectorView{Container: "running", Connections: 4}, Publications: []Publication{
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
