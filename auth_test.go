package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeCentrifugo speaks the Centrifugo JSON protocol like 629fm's public
// endpoint: a connect reply, then account:* RPC replies shaped like
// services/manager/notifications/rpc.go. One account (kosmolit / hunter22),
// one guest token, everything else is an invalid session.
type fakeCentrifugo struct {
	srv     *httptest.Server
	calls   atomic.Int32
	down    atomic.Bool
	mu      sync.Mutex
	revoked []string
}

const (
	accountJSON = `{"principalId":"6f1c2e1a-0000-4000-8000-000000000001","type":"account","username":"kosmolit","role":"admin","createdAt":"2026-01-01T00:00:00Z"}`
	guestJSON   = `{"principalId":"6f1c2e1a-0000-4000-8000-000000000002","type":"guest","role":"user","createdAt":"2026-01-01T00:00:00Z"}`
)

func newFakeCentrifugo(t *testing.T) *fakeCentrifugo {
	t.Helper()
	f := &fakeCentrifugo{}
	up := websocket.Upgrader{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var cmd struct {
				ID      uint32          `json:"id"`
				Connect json.RawMessage `json:"connect"`
				RPC     *struct {
					Method string            `json:"method"`
					Data   map[string]string `json:"data"`
				} `json:"rpc"`
			}
			if err := conn.ReadJSON(&cmd); err != nil {
				return
			}
			var reply string
			switch {
			case cmd.Connect != nil:
				// a ping and an unrelated push first, which the client must skip
				conn.WriteMessage(websocket.TextMessage, []byte("{}\n{\"push\":{\"channel\":\"x\"}}"))
				reply = `{"connect":{"client":"c1","version":"6.9.1 OSS","ping":25,"pong":true}}`
			case cmd.RPC != nil:
				f.calls.Add(1)
				reply = f.rpc(cmd.RPC.Method, cmd.RPC.Data)
			}
			conn.WriteMessage(websocket.TextMessage, []byte(strings.Replace(reply, "{", `{"id":`+itoa(cmd.ID)+`,`, 1)))
		}
	}))
	t.Cleanup(f.srv.Close)

	old := accounts
	accounts = newAccountRPC("ws" + strings.TrimPrefix(f.srv.URL, "http"))
	accounts.timeout = 2 * time.Second
	t.Cleanup(func() { accounts = old })
	resetSessionCache(t)
	return f
}

func (f *fakeCentrifugo) rpc(method string, data map[string]string) string {
	const exp = `"expiresAt":"2030-01-01T00:00:00Z"`
	switch method {
	case "account:resume":
		switch data["sessionToken"] {
		case "account-token":
			return `{"rpc":{"data":{` + exp + `,"principal":` + accountJSON + `}}}`
		case "guest-token":
			return `{"rpc":{"data":{` + exp + `,"principal":` + guestJSON + `}}}`
		}
		return `{"error":{"code":1005,"message":"invalid or expired session"}}`
	case "account:login":
		switch {
		case data["username"] == "slowpoke":
			return `{"error":{"code":1029,"message":"too many login attempts"}}`
		case data["username"] == "kosmolit" && data["password"] == "hunter22":
			return `{"rpc":{"data":{"token":"account-token",` + exp + `,"principal":` + accountJSON + `}}}`
		}
		return `{"error":{"code":1005,"message":"invalid session or credentials"}}`
	case "account:logout":
		f.mu.Lock()
		f.revoked = append(f.revoked, data["sessionToken"])
		f.mu.Unlock()
		return `{"rpc":{"data":{}}}`
	}
	return `{"error":{"code":1004,"message":"unknown account method"}}`
}

func itoa(n uint32) string { b, _ := json.Marshal(n); return string(b) }

func resetSessionCache(t *testing.T) {
	sessionCache.Lock()
	sessionCache.m = map[string]cachedSession{}
	sessionCache.Unlock()
	t.Cleanup(func() {
		sessionCache.Lock()
		sessionCache.m = map[string]cachedSession{}
		sessionCache.Unlock()
	})
}

func TestResolveSessionAccount(t *testing.T) {
	newFakeCentrifugo(t)
	id, err := resolveSession(context.Background(), "account-token")
	if err != nil {
		t.Fatal(err)
	}
	p := id.Principal
	if p.Type != "account" || p.Username == nil || *p.Username != "kosmolit" || p.Role != "admin" {
		t.Fatalf("unexpected principal %+v", p)
	}
	if id.ExpiresAt.Year() != 2030 {
		t.Fatalf("expiresAt = %v", id.ExpiresAt)
	}
}

func TestResolveSessionInvalidToken(t *testing.T) {
	newFakeCentrifugo(t)
	if _, err := resolveSession(context.Background(), "stale-token"); !errors.Is(err, errInvalidSession) {
		t.Fatalf("err = %v, want errInvalidSession", err)
	}
}

func TestResolveSessionIsCached(t *testing.T) {
	f := newFakeCentrifugo(t)
	for i := 0; i < 5; i++ {
		if _, err := resolveSession(context.Background(), "account-token"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("account:resume called %d times, want 1", n)
	}
}

// An outage keeps recently checked sessions alive, but is never mistaken for
// "logged out", and does not let unknown tokens in.
func TestOutageUsesRecentSessionOnly(t *testing.T) {
	f := newFakeCentrifugo(t)
	if _, err := resolveSession(context.Background(), "account-token"); err != nil {
		t.Fatal(err)
	}
	// age the cache entry past the fresh window
	sessionCache.Lock()
	e := sessionCache.m["account-token"]
	e.checked = time.Now().Add(-sessionCacheTTL - time.Second)
	sessionCache.m["account-token"] = e
	sessionCache.Unlock()

	f.down.Store(true)
	if _, err := resolveSession(context.Background(), "account-token"); err != nil {
		t.Fatalf("recent session refused during outage: %v", err)
	}
	_, err := resolveSession(context.Background(), "other-token")
	if err == nil || errors.Is(err, errInvalidSession) {
		t.Fatalf("err = %v, want a transport error", err)
	}

	sessionCache.Lock()
	e.checked = time.Now().Add(-sessionStaleTTL - time.Second)
	sessionCache.m["account-token"] = e
	sessionCache.Unlock()
	if _, err := resolveSession(context.Background(), "account-token"); err == nil {
		t.Fatal("stale session accepted during outage")
	}
}

// Guests are refused before the DB is touched, so a nil *sql.DB is fine.
func TestGuestsCannotPlay(t *testing.T) {
	newFakeCentrifugo(t)
	if _, _, err := userFromToken(context.Background(), nil, "guest-token"); !errors.Is(err, errNotAccount) {
		t.Fatalf("err = %v, want errNotAccount", err)
	}
}

func TestNoTokenIsNotLoggedIn(t *testing.T) {
	if _, _, err := userFromToken(context.Background(), nil, ""); !errors.Is(err, errNoSession) {
		t.Fatalf("err = %v, want errNoSession", err)
	}
}

func TestLoginSession(t *testing.T) {
	newFakeCentrifugo(t)
	token, id, err := loginSession(context.Background(), "kosmolit", "hunter22")
	if err != nil {
		t.Fatal(err)
	}
	if token != "account-token" || id.Principal.Role != "admin" {
		t.Fatalf("token %q, principal %+v", token, id.Principal)
	}
	if _, _, err := loginSession(context.Background(), "kosmolit", "wrong"); !errors.Is(err, errBadCredentials) {
		t.Fatalf("wrong password: err = %v", err)
	}
	if _, _, err := loginSession(context.Background(), "slowpoke", "whatever"); !errors.Is(err, errTooManyAttempts) {
		t.Fatalf("throttled: err = %v", err)
	}
}

func TestLoginHandlerStatusCodes(t *testing.T) {
	newFakeCentrifugo(t)
	cases := []struct {
		body   string
		origin string
		want   int
	}{
		{`{"username":"kosmolit","password":"wrong"}`, "", http.StatusUnauthorized},
		{`{"username":"slowpoke","password":"whatever"}`, "", http.StatusTooManyRequests},
		{`{"username":"","password":""}`, "", http.StatusBadRequest},
		{`{"username":"kosmolit","password":"hunter22"}`, "https://evil.example", http.StatusForbidden},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodPost, "http://game.test/login", strings.NewReader(c.body))
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		rec := httptest.NewRecorder()
		loginHandle(rec, req, nil)
		if rec.Code != c.want {
			t.Errorf("%s (origin %q): status %d, want %d: %s", c.body, c.origin, rec.Code, c.want, rec.Body)
		}
	}
}

func TestLogoutRevokesOnlyOwnedSessions(t *testing.T) {
	f := newFakeCentrifugo(t)
	for _, c := range []struct {
		cookie string
		revoke bool
	}{
		{ownedPrefix + "minted-token", true},
		{"adopted-token", false},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://game.test/logout", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: c.cookie})
		rec := httptest.NewRecorder()
		logoutHandle(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("logout status %d", rec.Code)
		}
		if sc := rec.Header().Get("Set-Cookie"); !strings.Contains(sc, sessionCookie+"=;") {
			t.Fatalf("cookie not cleared: %q", sc)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.revoked) != 1 || f.revoked[0] != "minted-token" {
		t.Fatalf("revoked %v, want only minted-token", f.revoked)
	}
}
