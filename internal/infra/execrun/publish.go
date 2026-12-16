package execrun

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"winterflow/internal/domain/command"
)

// ErrHistoryRestart refuses a history cursor of an earlier agent start: the
// reader starts again from the first page.
var ErrHistoryRestart = errors.New("the agent restarted since this history was first read; read it again from the start")

// historyPageMax bounds one history page, encoded (a package var so tests
// shorten it).
var historyPageMax = 1 << 20

// historyCursorRoom is kept free in a page for its next cursor.
const historyCursorRoom = 512

// OnChange sets the function every change of a run is published to, with
// the registry's revision: a run the daemon accepted, a run's end (not a
// start that failed), and a run the sweep adopts or ends. Set it before
// Sweep. f is called under the registry's lock: it must not block and must
// not call the registry.
func (g *Registry) OnChange(f func(command.ExecRunEvent)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.onChange = f
}

// Rev is the registry's revision: its epoch and the changes counted since.
func (g *Registry) Rev() command.RunsRev {
	g.mu.Lock()
	defer g.mu.Unlock()
	return command.RunsRev{Epoch: g.epoch, Seq: g.seq}
}

// publishLocked counts a change of r and publishes r as lists show it.
// g.mu held.
func (g *Registry) publishLocked(r command.Run) {
	g.seq++
	if g.onChange != nil {
		g.onChange(command.ExecRunEvent{Run: listed(r), Rev: command.RunsRev{Epoch: g.epoch, Seq: g.seq}})
	}
}

// historyCursor is the keyset of the last record a page answered.
type historyCursor struct {
	Epoch string `json:"e"`
	App   string `json:"a"`
	At    int64  `json:"t"` // start time, Unix milliseconds
	Run   string `json:"r"`
}

func (c historyCursor) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (historyCursor, error) {
	var c historyCursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || c.Epoch == "" || !command.ValidAppID(c.App) || !command.ValidRunID(c.Run) {
		return historyCursor{}, errors.New("invalid history cursor")
	}
	return c, nil
}

// historyBefore orders an app's runs newest first: start time in
// milliseconds, then run id, both descending.
func historyBefore(a, b command.Run) int {
	if c := b.StartedAt.UnixMilli() - a.StartedAt.UnixMilli(); c != 0 {
		if c > 0 {
			return 1
		}
		return -1
	}
	return strings.Compare(b.RunID, a.RunID)
}

// History answers a page of every app's kept runs, apps in name order and
// an app's runs newest first, as lists show them; failed starts and runs
// still starting are left out. The first page (cursor "") also carries the
// revision and the live runs (running and adopted), read together; a page
// opens the app folders from its cursor on only until it is full
// (historyPageMax encoded, at least one record). A cursor of an earlier
// agent start is ErrHistoryRestart.
func (g *Registry) History(cursor string) (command.ExecHistoryResponse, error) {
	select {
	case <-g.swept:
	case <-g.life.Done():
		return command.ExecHistoryResponse{}, errShutdown
	}
	var cur *historyCursor
	if cursor != "" {
		c, err := decodeCursor(cursor)
		if err != nil {
			return command.ExecHistoryResponse{}, err
		}
		if c.Epoch != g.epoch {
			return command.ExecHistoryResponse{}, ErrHistoryRestart
		}
		cur = &c
	}
	resp := command.ExecHistoryResponse{Runs: []command.Run{}}
	if cur == nil {
		g.mu.Lock()
		resp.Rev = command.RunsRev{Epoch: g.epoch, Seq: g.seq}
		resp.Live = []command.RunKey{}
		for _, lv := range g.runs {
			if lv.rec.Status != command.RunStarting {
				resp.Live = append(resp.Live, command.RunKey{AppID: lv.rec.AppID, RunID: lv.rec.RunID, StartedAt: lv.rec.StartedAt})
			}
		}
		g.mu.Unlock()
		slices.SortFunc(resp.Live, func(a, b command.RunKey) int {
			if c := strings.Compare(a.AppID, b.AppID); c != 0 {
				return c
			}
			return strings.Compare(a.RunID, b.RunID)
		})
	}
	head, err := json.Marshal(resp)
	if err != nil {
		return command.ExecHistoryResponse{}, err
	}
	size := len(head) + historyCursorRoom
	from := ""
	if cur != nil {
		from = cur.App
	}
	apps, err := g.store.appsFrom(from)
	if err != nil {
		return command.ExecHistoryResponse{}, err
	}
	for _, app := range apps {
		runs, err := g.historyApp(app)
		if err != nil {
			return command.ExecHistoryResponse{}, fmt.Errorf("app %s: %w", app, err)
		}
		for _, r := range runs {
			if cur != nil && app == cur.App && historyBefore(r, command.Run{RunID: cur.Run, StartedAt: time.UnixMilli(cur.At)}) <= 0 {
				continue // at or before the cursor
			}
			b, err := json.Marshal(r)
			if err != nil {
				return command.ExecHistoryResponse{}, err
			}
			if len(resp.Runs) > 0 && size+len(b)+1 > historyPageMax {
				last := resp.Runs[len(resp.Runs)-1]
				resp.NextCursor = historyCursor{Epoch: g.epoch, App: last.AppID, At: last.StartedAt.UnixMilli(), Run: last.RunID}.encode()
				return resp, nil
			}
			resp.Runs = append(resp.Runs, r)
			size += len(b) + 1
		}
	}
	return resp, nil
}

// historyApp is an app's runs for History, newest first: a tracked run as
// the registry holds it, an unsaved final record from memory, the rest from
// disk. A record that reads live on disk but is no longer tracked is read
// again (a run that just ended wrote its end before it let go): one gone
// meanwhile or still live (a stale record the sweep could not rewrite) is
// left out; a failed read fails the page, since a run left out could be
// marked lost.
func (g *Registry) historyApp(app string) ([]command.Run, error) {
	g.mu.Lock()
	closed := g.closed[app]
	g.mu.Unlock()
	if closed {
		return nil, nil
	}
	stored, err := g.store.List(app)
	if err != nil {
		return nil, err
	}
	tracked := map[int]*live{}
	var reread []int
	g.mu.Lock()
	for i, r := range stored {
		k := runKey{app, r.RunID}
		if lv := g.runs[k]; lv != nil {
			tracked[i] = lv
		} else if u, ok := g.unsaved[k]; ok {
			stored[i] = u
		} else if !ended(r.Status) {
			reread = append(reread, i)
		}
	}
	g.mu.Unlock()
	for i, lv := range tracked {
		stored[i] = g.view(lv)
	}
	for _, i := range reread {
		r, ok, err := g.reread(app, stored[i].RunID)
		if err != nil {
			return nil, err
		}
		if ok {
			stored[i] = r
		}
	}
	runs := make([]command.Run, 0, len(stored))
	for i, r := range stored {
		if r.StartFailed || r.Status == command.RunStarting {
			continue
		}
		if !ended(r.Status) && tracked[i] == nil {
			continue
		}
		runs = append(runs, listed(r))
	}
	slices.SortFunc(runs, historyBefore)
	return runs, nil
}
