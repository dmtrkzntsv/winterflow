package contract_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	agentruntime "winterflow/internal/app/agent/runtime"
	happ "winterflow/internal/app/web/handler/app"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/codec"
	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/util"
)

// cloudLink stands for the agent's stream to a hub, in both directions. While it
// is down a command gets the hub's answer for an agent that is not there, and an
// event is refused, as the stream does.
type cloudLink struct {
	up    atomic.Bool
	agent appagent.CommandRunner
	send  appagent.EventSink
}

func (l *cloudLink) Dispatch(ctx context.Context, req *proto.RequestEnvelope) *proto.ResponseEnvelope {
	if l.up.Load() {
		return l.agent.Dispatch(ctx, req)
	}
	resp, _ := codec.EncodeResponse(req.GetBase().GetAgentId(), req.GetRequestId(), command.Type(req.GetType()),
		proto.ResponseCode_RESPONSE_CODE_SERVER_ERROR, bus.ErrDeliveryFailed, nil)
	return resp
}

func (l *cloudLink) event(kind bus.EventKind, payload []byte) error {
	if !l.up.Load() {
		return errors.New("no active stream")
	}
	return l.send(kind, payload)
}

// bothSides is one real agent with a docker that only notes its calls, the
// cloud's API that its server belongs to, and its local UI.
type bothSides struct {
	t      *testing.T
	sid    string
	link   *cloudLink
	rt     *agentruntime.Runtime
	docker string // the file with docker's calls
	cloud  *env
	owner  *client
	local  *consoleEnv
	answer func(requestID string) event
}

func newBothSides(t *testing.T) *bothSides {
	t.Helper()
	cloud := newEnv(t)
	link := &cloudLink{}
	cloud.agent.real = link
	owner := cloud.claim(t)
	s := &bothSides{t: t, sid: owner.serverID(t), link: link, cloud: cloud, owner: owner}

	bin := t.TempDir()
	data, err := os.MkdirTemp("", "winterflow-test-")
	if err != nil {
		t.Fatal(err)
	}
	s.docker = filepath.Join(bin, "calls")
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$*\" >>"+s.docker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"PATH": bin, "DOCKER_HOST": "unix://" + filepath.Join(bin, "none.sock"),
		"AGENT_DATA_DIR": data, "HUB_CERT_DIR": t.TempDir(), "AGENT_ID": s.sid,
		"INGRESS_ENABLED": "false", "METRICS_ENABLED": "false",
	} {
		t.Setenv(name, value)
	}
	// The agent's goroutines end shortly after its context and may still write.
	t.Cleanup(func() {
		for gone, tries := 0, 0; gone < 5 && tries < 200; tries++ {
			if _, err := os.Lstat(data); errors.Is(err, fs.ErrNotExist) {
				gone++
			} else {
				gone = 0
				_ = os.RemoveAll(data)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	cfg := config.NewServerConfig("connected")
	if _, _, err := cert.EnsureAgentIdentity(cfg.GetHubCertDir(), s.sid); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	to := func(b bus.Bus, cfg *config.ServerConfig) appagent.EventSink {
		return func(kind bus.EventKind, payload []byte) error {
			return b.Publish(ctx, cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: s.sid, Kind: kind, Payload: payload})
		}
	}
	var local atomic.Pointer[consoleEnv]
	events := appagent.NewFanout(testLog, link.event, func(kind bus.EventKind, payload []byte) error {
		if e := local.Load(); e != nil {
			return to(e.bus, e.cfg)(kind, payload)
		}
		return nil
	})
	go events.Run(ctx)
	s.rt = agentruntime.New(ctx, cfg, events.Send, testLog)
	link.agent, link.send = s.rt.Dispatcher, to(cloud.bus, cloud.cfg)
	s.local = startConsoleEnv(t, cfg, &fakeAgent{real: s.rt.Dispatcher}, s.sid)
	local.Store(s.local)
	s.answer = s.local.answers(t)
	if err := bootstrap.PublishCapabilities(ctx, s.local.bus, cfg, s.sid, s.rt); err != nil {
		t.Fatal(err)
	}
	s.rt.Run(ctx)
	s.connect()
	// Each side compares an edit only once it knows that the agent does.
	eventually(t, func() bool {
		a, errA := cloud.deps.ServerRepository.ServerHasFeature(cloud.ctx, s.sid, command.FeatureAppBase)
		b, errB := s.local.deps.ServerRepository.ServerHasFeature(s.local.ctx, s.sid, command.FeatureAppBase)
		return errA == nil && errB == nil && a && b
	})
	return s
}

// connect brings the stream up: as a hub does, it tells the API what the agent
// can, and the agent sends its state again.
func (s *bothSides) connect() {
	s.t.Helper()
	s.link.up.Store(true)
	if err := bootstrap.PublishCapabilities(s.cloud.ctx, s.cloud.bus, s.cloud.cfg, s.sid, s.rt); err != nil {
		s.t.Fatal(err)
	}
	s.rt.Announce()
}

// do runs a command from the local UI to its end and decodes its result into v,
// when that is not nil.
func (s *bothSides) do(k call, v any) {
	s.t.Helper()
	if n := s.ask(k); n.Error != "" {
		s.t.Fatalf("%s %s in the local UI: %s", k.Method, k.Path, n.Error)
	} else if v != nil {
		if err := json.Unmarshal(n.Payload, v); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *bothSides) ask(k call) event {
	s.t.Helper()
	rec := s.local.do(k)
	var out struct {
		Data struct {
			RequestID string `json:"request_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusAccepted || out.Data.RequestID == "" {
		s.t.Fatalf("%s %s in the local UI = %d %s", k.Method, k.Path, rec.Code, rec.Body)
	}
	return s.answer(out.Data.RequestID)
}

// save is the editor's save of an app with one service that runs image.
func (s *bothSides) save(name, color, image string, fields map[string]any) call {
	app := map[string]any{"name": name, "icon": "box", "color": color}
	if id, ok := fields["id"]; ok {
		app["id"] = id
	}
	// The config is what the agent stores, so the editor repeats these in it.
	body := map[string]any{"server_id": s.sid, "app": app, "config": map[string]any{"name": name, "icon": "box", "color": color, "files": []map[string]any{{"filename": "compose.yaml"}}}, "save_id": util.GenerateID(),
		"files": []map[string]any{{"name": "compose.yaml", "content": "services:\n  web:\n    image: " + image + "\n"}}}
	maps.Copy(body, fields)
	delete(body, "id")
	return post("/api/v1/app/save-app", body)
}

func (s *bothSides) getApp(id string) call {
	q := sq(s.sid)
	q.Set("app_id", id)
	return get("/api/v1/app/get-app", q)
}

// waitForLists waits until both sides list these apps and no others, as
// name/color by id.
func (s *bothSides) waitForLists(want map[string]string) {
	s.t.Helper()
	s.waitForList("the local UI", want, func() []byte { return s.local.do(get("/api/v1/app/get-apps", sq(s.sid))).Body.Bytes() })
	s.waitForList("the cloud", want, func() []byte {
		return s.owner.get(s.t, "/api/v1/app/get-apps", sq(s.sid)).expect(s.t, http.StatusOK).Body
	})
}

func listed(body []byte) map[string]string {
	var out struct{ Data happ.GetAppsResponse }
	_ = json.Unmarshal(body, &out)
	apps := map[string]string{}
	for _, a := range out.Data.Apps {
		apps[a.ID] = a.Name + "/" + a.Color
	}
	return apps
}

func (s *bothSides) waitForList(side string, want map[string]string, read func() []byte) {
	s.t.Helper()
	var got map[string]string
	for deadline := time.Now().Add(resultTimeout); ; time.Sleep(10 * time.Millisecond) {
		if got = listed(read()); maps.Equal(got, want) {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("%s lists %v, want %v", side, got, want)
		}
	}
}

// editAndRestart changes an app's color and image in the local UI, where it was
// signed in to with a key, and restarts it.
func (s *bothSides) editAndRestart(id, name, color, image string) {
	s.t.Helper()
	var app command.GetAppResponse
	s.do(s.getApp(id), &app)
	if app.Base == "" {
		s.t.Fatal("get-app answers no base")
	}
	s.do(s.save(name, color, image, map[string]any{"id": id, "base": app.Base}), nil)
	before := s.restarts()
	s.do(post("/api/v1/app/control-app", map[string]any{"server_id": s.sid, "app_id": id, "action": "restart"}), nil)
	if s.restarts() == before {
		s.t.Error("docker was not asked to restart the app")
	}
}

// restarts counts docker's restarts.
func (s *bothSides) restarts() (n int) {
	s.t.Helper()
	raw, err := os.ReadFile(s.docker)
	if err != nil {
		s.t.Fatal(err)
	}
	for line := range strings.Lines(string(raw)) {
		if strings.Contains(line, " restart") {
			n++
		}
	}
	return n
}

// TestConsoleBesideTheCloud: a server connected to the cloud is managed from
// its local UI with the cloud there and without it, and the cloud has the same
// apps again once it is back.
func TestConsoleBesideTheCloud(t *testing.T) {
	s := newBothSides(t)
	signIn := func(label string) {
		t.Helper()
		key, _ := newRecoveryKey(t, s.local.deps, label)
		rec := s.local.do(post("/api/v1/auth/recover", map[string]string{"key": key}))
		cookies := rec.Result().Cookies()
		if rec.Code != http.StatusOK || len(cookies) != 1 {
			t.Fatalf("sign-in = %d %s", rec.Code, rec.Body)
		}
		s.local.session = cookies[0].Value
	}
	signIn("first")

	// Made in the cloud, seen and changed here.
	create := func(name string) string {
		t.Helper()
		var saved command.SaveAppResponse
		s.owner.succeed(t, s.save(name, "#112233", "nginx", nil), &saved)
		return saved.AppID
	}
	shop, old := create("shop"), create("old")
	s.waitForLists(map[string]string{shop: "shop/#112233", old: "old/#112233"})
	var opened command.GetAppResponse // an editor in the cloud, left open
	s.owner.succeed(t, s.getApp(shop), &opened)
	s.editAndRestart(shop, "shop", "#aa0000", "nginx:1")
	s.waitForLists(map[string]string{shop: "shop/#aa0000", old: "old/#112233"})
	s.owner.failWith(t, s.save("shop", "#00bb00", "nginx:9", map[string]any{"id": shop, "base": opened.Base}), command.StaleAppText)

	// And the other way round.
	s.do(s.getApp(shop), &opened)
	var fresh command.GetAppResponse
	s.owner.succeed(t, s.getApp(shop), &fresh)
	s.owner.succeed(t, s.save("shop", "#0000cc", "nginx:2", map[string]any{"id": shop, "base": fresh.Base}), nil)
	if n := s.ask(s.save("shop", "#00bb00", "nginx:9", map[string]any{"id": shop, "base": opened.Base})); n.Error != command.StaleAppText {
		t.Errorf("a stale editor in the local UI: %q", n.Error)
	}
	s.waitForLists(map[string]string{shop: "shop/#0000cc", old: "old/#112233"})

	change := func(color, image, shopName, newName string, gone string) (made string) {
		t.Helper()
		s.editAndRestart(shop, shopName, color, image)
		made = util.GenerateID()
		s.do(s.save(newName, "#445566", "redis", map[string]any{"new_app_id": made}), nil)
		var app command.GetAppResponse
		s.do(s.getApp(shop), &app)
		s.do(post("/api/v1/app/rename-app", map[string]any{"server_id": s.sid, "app_id": shop, "name": shopName + "-two", "base": app.Base}), nil)
		s.do(post("/api/v1/app/delete-app", map[string]any{"server_id": s.sid, "app_id": gone}), nil)
		return made
	}
	blog := change("#101010", "nginx:3", "shop", "blog", old)
	s.waitForLists(map[string]string{shop: "shop-two/#101010", blog: "blog/#445566"})

	// The hub is gone. Another browser signs in with another key.
	s.link.up.Store(false)
	signIn("second")
	wiki := change("#202020", "nginx:4", "store", "wiki", blog)
	want := map[string]string{shop: "store-two/#202020", wiki: "wiki/#445566"}
	s.waitForList("the local UI", want, func() []byte { return s.local.do(get("/api/v1/app/get-apps", sq(s.sid))).Body.Bytes() })
	s.owner.failWith(t, s.getApp(shop), bus.ErrDeliveryFailed)
	if got := listed(s.owner.get(t, "/api/v1/app/get-apps", sq(s.sid)).Body); !maps.Equal(got, map[string]string{shop: "shop-two/#101010", blog: "blog/#445566"}) {
		t.Errorf("without the hub the cloud lists %v", got)
	}

	s.connect()
	s.waitForLists(want)
	s.owner.succeed(t, s.getApp(shop), &fresh)
	if len(fresh.App.Files) != 1 || !strings.Contains(string(fresh.App.Files[0].Content), "nginx:4") {
		t.Errorf("the cloud reads %+v", fresh.App.Files)
	}
	s.owner.succeed(t, s.save("store", "#303030", "nginx:5", map[string]any{"id": shop, "base": fresh.Base}), nil)
	s.waitForLists(map[string]string{shop: "store/#303030", wiki: "wiki/#445566"})
}
