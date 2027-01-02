// Package leave tells Winterflow cloud that this server left it.
package leave

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/agentsig"
	"winterflow/pkg/config"
)

// timeout bounds the whole request. A variable for the test.
var timeout = 10 * time.Second

// Tell has the cloud take the server in serverstate.DisconnectedFile off its
// list, signed with the agent's key. Call it only once the server can't go back
// (serverstate.MarkConverted). Telling it again changes nothing there. An older
// API, which doesn't know the request and answers 404, is no error: it shows the
// server as offline until somebody removes it.
func Tell(ctx context.Context, cfg *config.ServerConfig) error {
	// The file says which server it is: AGENT_ID may be an earlier one's.
	d, err := serverstate.ReadDisconnected(cfg.GetAgentDataDir())
	if err != nil {
		return err
	}
	if d == nil {
		return errors.New("this server was not disconnected")
	}
	key, err := agentsig.LoadKey(cfg.GetAgentKeyPath())
	if err != nil {
		return fmt.Errorf("agent key: %w", err)
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	nonce, now := hex.EncodeToString(random[:]), time.Now().Unix()
	sig, err := agentsig.SignDisconnect(key, d.ServerID, now, nonce)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"server_id": d.ServerID, "timestamp": now, "nonce": nonce})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.GetWinterflowAPIURL()+"/api/v1/agent/disconnect", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(agentsig.Header, sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	var answer struct {
		Message string `json:"message"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = json.Unmarshal(raw, &answer)
	return fmt.Errorf("the API answered %d: %s", resp.StatusCode, command.ExternalText(answer.Message))
}
