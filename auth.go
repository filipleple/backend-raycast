package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
)

// Accounts live in 629fm (629Manager), not here. The game server reaches
// 629fm's account service through its public Centrifugo endpoint (see
// centrifugo.go), as a browser on 629fm.com would:
//
//   - POST /login trades a 629fm username + password for a 629fm session
//     (account:login), minted for the game and revoked again on POST /logout.
//   - POST /session (Authorization: Bearer) adopts a session token the browser
//     already holds, for when the game is served same-origin with 629fm.
//
// Either way the token sits in an HttpOnly cookie and every authenticated
// request re-checks it with account:resume (cached briefly), so 629fm logouts
// and role changes reach the game within sessionCacheTTL. Only `account`
// principals (not guests) may play. Our own DB just maps a principal to the
// int player ID the engine uses, plus game-only data (avatars).

//
// Types
//

type User struct {
	ID          int    `json:"id"`
	PrincipalID string `json:"-"`
	Username    string `json:"username"`
	IsAdmin     bool   `json:"is_admin"`
}

type MessageResponse struct {
	Message string `json:"message"`
}

type ErrorResponse struct {
	Error string `json:"error"`
}

// principal is the subset of the account service's principal we use.
type principal struct {
	PrincipalID string  `json:"principalId"`
	Type        string  `json:"type"` // guest | account
	Username    *string `json:"username"`
	Role        string  `json:"role"` // user | moderator | admin
}

type sessionIdentity struct {
	ExpiresAt time.Time `json:"expiresAt"`
	Principal principal `json:"principal"`
}

var (
	errNoSession       = errors.New("not logged in")
	errInvalidSession  = errors.New("629fm session is invalid or expired; log in again")
	errNotAccount      = errors.New("only logged-in 629fm accounts can play")
	errBadCredentials  = errors.New("invalid username or password")
	errTooManyAttempts = errors.New("too many login attempts, try again later")
)

//
// 629fm sessions
//

const (
	sessionCookie = "session_token"
	// ownedPrefix marks cookie values holding a session this server minted via
	// /login; only those are revoked on /logout. Adopted tokens (/session)
	// belong to the browser's 629fm login and are only forgotten.
	ownedPrefix = "own."

	sessionCacheTTL = 30 * time.Second
	// sessionStaleTTL is how long a previously valid session keeps working
	// while 629fm cannot be reached.
	sessionStaleTTL   = 10 * time.Minute
	sessionCacheLimit = 10000
)

var accounts = newAccountRPC(envOr("ACCOUNTS_RPC_URL", "wss://629fm.com/connection/websocket"))

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type cachedSession struct {
	id      sessionIdentity
	checked time.Time
}

// sessionCache holds recent account:resume results keyed by token. Only valid
// sessions are cached; invalid ones are re-checked every time.
var sessionCache = struct {
	sync.Mutex
	m map[string]cachedSession
}{m: map[string]cachedSession{}}

func cacheSession(token string, id sessionIdentity) {
	sessionCache.Lock()
	defer sessionCache.Unlock()
	if len(sessionCache.m) >= sessionCacheLimit {
		now := time.Now()
		for k, v := range sessionCache.m {
			if now.Sub(v.checked) > sessionStaleTTL || now.After(v.id.ExpiresAt) {
				delete(sessionCache.m, k)
			}
		}
		if len(sessionCache.m) >= sessionCacheLimit {
			sessionCache.m = map[string]cachedSession{}
		}
	}
	sessionCache.m[token] = cachedSession{id: id, checked: time.Now()}
}

func forgetSession(token string) {
	sessionCache.Lock()
	delete(sessionCache.m, token)
	sessionCache.Unlock()
}

// resolveSession returns the identity behind a 629fm session token, from the
// cache when fresh, otherwise via account:resume. If 629fm is unreachable, a
// session seen valid within sessionStaleTTL keeps working.
func resolveSession(ctx context.Context, token string) (sessionIdentity, error) {
	now := time.Now()
	sessionCache.Lock()
	cached, ok := sessionCache.m[token]
	sessionCache.Unlock()
	if ok && now.After(cached.id.ExpiresAt) {
		forgetSession(token)
		ok = false
	}
	if ok && now.Sub(cached.checked) < sessionCacheTTL {
		return cached.id, nil
	}

	var id sessionIdentity
	err := accounts.call(ctx, "account:resume", map[string]string{"sessionToken": token}, &id)
	var rpcErr *rpcError
	switch {
	case err == nil:
		cacheSession(token, id)
		return id, nil
	case errors.As(err, &rpcErr) && (rpcErr.Code == rpcCodeInvalidSession || rpcErr.Code == rpcCodeInvalidArgument):
		forgetSession(token)
		return sessionIdentity{}, errInvalidSession
	case ok && now.Sub(cached.checked) < sessionStaleTTL:
		log.Printf("auth: 629fm unreachable, using a session checked %s ago: %v", now.Sub(cached.checked).Round(time.Second), err)
		return cached.id, nil
	default:
		return sessionIdentity{}, err
	}
}

// loginSession logs a 629fm account in and returns the new session.
func loginSession(ctx context.Context, username, password string) (token string, id sessionIdentity, err error) {
	var res struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expiresAt"`
		Principal principal `json:"principal"`
	}
	err = accounts.call(ctx, "account:login", map[string]string{"username": username, "password": password}, &res)
	var rpcErr *rpcError
	switch {
	case err == nil:
	case errors.As(err, &rpcErr) && (rpcErr.Code == rpcCodeInvalidSession || rpcErr.Code == rpcCodeInvalidArgument):
		return "", sessionIdentity{}, errBadCredentials
	case errors.As(err, &rpcErr) && rpcErr.Code == rpcCodeTooManyAttempts:
		return "", sessionIdentity{}, errTooManyAttempts
	default:
		return "", sessionIdentity{}, err
	}
	if res.Token == "" {
		return "", sessionIdentity{}, errors.New("629fm: login returned no token")
	}
	id = sessionIdentity{ExpiresAt: res.ExpiresAt, Principal: res.Principal}
	cacheSession(res.Token, id)
	return res.Token, id, nil
}

// cookieToken returns the 629fm token held in the session cookie and whether
// this server minted it.
func cookieToken(r *http.Request) (token string, owned bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", false
	}
	if t, ok := strings.CutPrefix(c.Value, ownedPrefix); ok {
		return t, true
	}
	return c.Value, false
}

// userFromIdentity checks the principal may play and maps it to a player row,
// creating it on first sight and keeping its username in step with 629fm.
func userFromIdentity(ctx context.Context, db *sql.DB, id sessionIdentity) (User, error) {
	p := id.Principal
	if p.Type != "account" || p.Username == nil || *p.Username == "" {
		return User{}, errNotAccount
	}
	user := User{PrincipalID: p.PrincipalID, Username: *p.Username, IsAdmin: p.Role == "admin"}
	err := db.QueryRowContext(ctx, `
		INSERT INTO players (principal_id, username) VALUES ($1, $2)
		ON CONFLICT (principal_id) DO UPDATE SET username = EXCLUDED.username
		RETURNING id
	`, user.PrincipalID, user.Username).Scan(&user.ID)
	if err != nil {
		return User{}, fmt.Errorf("player upsert: %w", err)
	}
	return user, nil
}

// userFromToken resolves a 629fm token to a player.
func userFromToken(ctx context.Context, db *sql.DB, token string) (User, time.Time, error) {
	if token == "" {
		return User{}, time.Time{}, errNoSession
	}
	id, err := resolveSession(ctx, token)
	if err != nil {
		return User{}, time.Time{}, err
	}
	user, err := userFromIdentity(ctx, db, id)
	return user, id.ExpiresAt, err
}

func getUserBySessionCookie(db *sql.DB, r *http.Request) (User, error) {
	token, _ := cookieToken(r)
	user, _, err := userFromToken(r.Context(), db, token)
	return user, err
}

// writeAuthError maps an auth failure to a response; 629fm outages are
// logged and reported as 503 rather than as "not logged in".
func writeAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errNoSession), errors.Is(err, errInvalidSession), errors.Is(err, errBadCredentials):
		writeJSON(w, http.StatusUnauthorized, ErrorResponse{Error: err.Error()})
	case errors.Is(err, errNotAccount):
		writeJSON(w, http.StatusForbidden, ErrorResponse{Error: err.Error()})
	case errors.Is(err, errTooManyAttempts):
		writeJSON(w, http.StatusTooManyRequests, ErrorResponse{Error: err.Error()})
	default:
		log.Println("auth:", err)
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "629fm accounts are unavailable, try again later"})
	}
}

//
// Helpers
//

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Println("json encode error:", err)
	}
}

func readJSON(r *http.Request, dst any) error {
	return json.NewDecoder(r.Body).Decode(dst)
}

//
// DB interactions
//

func connectPostgresDB() *sql.DB {
	// allow overriding the database URL
	connString := os.Getenv("DATABASE_URL")
	if connString == "" {
		connString = "user=myuser dbname=myapp password=strongpassword host=localhost port=5432 sslmode=disable"
	}
	log.Println("connecting to the database at: ", connString)

	db, err := sql.Open("postgres", connString)
	if err != nil {
		log.Fatal("sql.Open error:", err)
	}

	if err := db.Ping(); err != nil {
		log.Fatal("db.Ping error:", err)
	}

	fmt.Println("connected to postgres")
	return db
}

func updateAvatar(db *sql.DB, playerID int, avatar []byte, mimeType, filename string) error {
	_, err := db.Exec(
		`UPDATE players
		 SET avatar = $1, avatar_mime = $2, avatar_filename = $3
		 WHERE id = $4`,
		avatar, mimeType, filename, playerID,
	)
	return err
}

func getAvatar(db *sql.DB, playerID int) ([]byte, string, string, error) {
	var data []byte
	var mimeType sql.NullString
	var filename sql.NullString

	err := db.QueryRow(
		`SELECT avatar, avatar_mime, avatar_filename
		 FROM players
		 WHERE id = $1`,
		playerID,
	).Scan(&data, &mimeType, &filename)

	if err != nil {
		return nil, "", "", err
	}

	return data, mimeType.String, filename.String, nil
}

//
// Handlers
//

func setSessionCookie(w http.ResponseWriter, r *http.Request, value string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:  sessionCookie,
		Value: value,
		// No Path: the browser defaults it to this request's directory, which
		// is / when served on its own domain and the prefix behind a proxy.
		Expires:  expires,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

// sessionHandle reports the logged-in player (GET, from the cookie), or
// adopts the browser's 629fm token (POST, Authorization: Bearer) and sets the
// cookie from it.
func sessionHandle(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	switch r.Method {
	case http.MethodGet:
		user, err := getUserBySessionCookie(db, r)
		if err != nil {
			writeAuthError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, user)
	case http.MethodPost:
		if !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, ErrorResponse{Error: "cross-origin request refused"})
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			writeAuthError(w, errNoSession)
			return
		}
		token = strings.TrimSpace(token)
		user, expires, err := userFromToken(r.Context(), db, token)
		if err != nil {
			writeAuthError(w, err)
			return
		}
		setSessionCookie(w, r, token, expires)
		writeJSON(w, http.StatusOK, user)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "use GET or POST"})
	}
}

// loginHandle logs in with a 629fm username + password.
func loginHandle(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "use POST"})
		return
	}
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Error: "cross-origin request refused"})
		return
	}
	var creds struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := readJSON(r, &creds); err != nil || creds.Username == "" || creds.Password == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "username and password required"})
		return
	}
	token, id, err := loginSession(r.Context(), strings.TrimSpace(creds.Username), creds.Password)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	user, err := userFromIdentity(r.Context(), db, id)
	if err != nil {
		// a guest can't log in with a password, so this is a DB failure
		revokeSession(token)
		writeAuthError(w, err)
		return
	}
	setSessionCookie(w, r, ownedPrefix+token, id.ExpiresAt)
	writeJSON(w, http.StatusOK, user)
}

// logoutHandle clears the cookie, revoking the 629fm session if this server
// minted it.
func logoutHandle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "use POST"})
		return
	}
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Error: "cross-origin request refused"})
		return
	}
	if token, owned := cookieToken(r); token != "" {
		forgetSession(token)
		if owned {
			revokeSession(token)
		}
	}
	setSessionCookie(w, r, "", time.Unix(1, 0))
	writeJSON(w, http.StatusOK, MessageResponse{Message: "logged out"})
}

func revokeSession(token string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := accounts.call(ctx, "account:logout", map[string]string{"sessionToken": token}, nil); err != nil {
		log.Println("auth: revoking 629fm session:", err)
	}
}

func uploadAvatarHandle(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "use POST"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 5<<20) // 5 MB max

	if err := r.ParseMultipartForm(5 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid multipart form or file too large"})
		return
	}

	user, err := getUserBySessionCookie(db, r)
	if err != nil {
		writeAuthError(w, err)
		return
	}

	file, header, err := r.FormFile("avatar")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "missing avatar file"})
		return
	}
	defer file.Close()

	sniff := make([]byte, 512)
	n, err := file.Read(sniff)
	if err != nil && err != io.EOF {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "failed to read file"})
		return
	}

	mimeType := http.DetectContentType(sniff[:n])
	if mimeType != "image/png" && mimeType != "image/gif" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "only PNG and GIF are allowed"})
		return
	}

	if _, err := file.Seek(0, 0); err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to reset file reader"})
		return
	}

	data, err := io.ReadAll(file)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to read avatar"})
		return
	}

	if len(data) == 0 {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "empty file"})
		return
	}

	if err := updateAvatar(db, user.ID, data, mimeType, header.Filename); err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to save avatar"})
		return
	}

	writeJSON(w, http.StatusOK, MessageResponse{
		Message: fmt.Sprintf("avatar uploaded for %s", user.Username),
	})
}

func avatarHandle(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "use GET"})
		return
	}

	user, err := getUserBySessionCookie(db, r)
	if err != nil {
		writeAuthError(w, err)
		return
	}

	data, mimeType, filename, err := getAvatar(db, user.ID)
	if err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "user not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to fetch avatar"})
		return
	}

	if len(data) == 0 {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "avatar not set"})
		return
	}

	w.Header().Set("Content-Type", mimeType)
	if filename != "" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename=%q`, filename))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
