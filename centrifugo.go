package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// accountRPC calls 629fm's account methods (account:resume, account:login,
// account:logout) over its public Centrifugo endpoint, the same connection and
// commands a browser on 629fm.com uses. Each call opens its own short-lived
// connection: connect, one RPC, close. Calls are rare (logins, and session
// checks behind the cache in auth.go), so there is no connection to keep alive.
type accountRPC struct {
	url     string
	timeout time.Duration
	dialer  *websocket.Dialer
}

// rpcError is an error reply from Centrifugo or from the account service
// behind it.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("629fm rpc error %d: %s", e.Code, e.Message) }

// Account service error codes (services/manager/notifications/rpc.go).
const (
	rpcCodeInvalidArgument = 1000
	rpcCodeInvalidSession  = 1005 // also wrong username/password on login
	rpcCodeTooManyAttempts = 1029
)

func newAccountRPC(url string) *accountRPC {
	return &accountRPC{
		url:     url,
		timeout: 8 * time.Second,
		dialer:  &websocket.Dialer{HandshakeTimeout: 8 * time.Second, Proxy: http.ProxyFromEnvironment},
	}
}

type centrifugoReply struct {
	ID      uint32           `json:"id"`
	Error   *rpcError        `json:"error"`
	Connect *json.RawMessage `json:"connect"`
	RPC     *struct {
		Data json.RawMessage `json:"data"`
	} `json:"rpc"`
}

// call runs one RPC and decodes its result data into out (if non-nil). An
// error reply comes back as *rpcError; anything else (dial, timeout, protocol)
// is a transport error.
func (c *accountRPC) call(ctx context.Context, method string, data, out any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	header := http.Header{"User-Agent": []string{"raycast-server"}}
	conn, _, err := c.dialer.DialContext(ctx, c.url, header)
	if err != nil {
		return fmt.Errorf("629fm: dial %s: %w", c.url, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetReadDeadline(deadline)
		conn.SetWriteDeadline(deadline)
	}

	if err := conn.WriteJSON(map[string]any{"id": 1, "connect": map[string]any{"name": "raycast"}}); err != nil {
		return fmt.Errorf("629fm: connect: %w", err)
	}
	if _, err := readReply(conn, 1); err != nil {
		return err
	}

	rpc := map[string]any{"method": method, "data": data}
	if err := conn.WriteJSON(map[string]any{"id": 2, "rpc": rpc}); err != nil {
		return fmt.Errorf("629fm: %s: %w", method, err)
	}
	reply, err := readReply(conn, 2)
	if err != nil {
		return err
	}
	if reply.RPC == nil {
		return fmt.Errorf("629fm: %s: reply has no rpc result", method)
	}
	if out != nil {
		if err := json.Unmarshal(reply.RPC.Data, out); err != nil {
			return fmt.Errorf("629fm: %s: decoding result: %w", method, err)
		}
	}
	return nil
}

// readReply reads frames until the reply to command id arrives, skipping
// pings and pushes. Centrifugo may put several newline-separated JSON
// messages in one frame.
func readReply(conn *websocket.Conn, id uint32) (centrifugoReply, error) {
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			return centrifugoReply{}, fmt.Errorf("629fm: waiting for reply %d: %w", id, err)
		}
		dec := json.NewDecoder(bytes.NewReader(frame))
		for {
			var reply centrifugoReply
			if err := dec.Decode(&reply); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return centrifugoReply{}, fmt.Errorf("629fm: bad frame: %w", err)
			}
			if reply.ID != id {
				continue
			}
			if reply.Error != nil {
				return reply, reply.Error
			}
			return reply, nil
		}
	}
}
