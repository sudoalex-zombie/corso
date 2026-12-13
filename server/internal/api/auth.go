package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/bcrypt"

	"github.com/sudoalex-zombie/corso/server/internal/product"
	"github.com/sudoalex-zombie/corso/server/internal/secrets"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

const (
	sessionCookie = product.Slug + "_session"
	sessionTTL    = 12 * time.Hour
)

// dummyHash keeps sign-in timing the same for unknown users.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("not-a-real-password"), 12)

var roleRank = map[string]int{"viewer": 1, "operator": 2, "admin": 3}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	ver, _ := s.Store.SchemaVersion(r.Context())
	writeJSON(w, 200, map[string]any{"name": product.Name, "version": product.Version, "schema": ver})
}

// EnsureSetupToken writes a one-time setup token if no users exist yet. The
// installer prints it; the first-run screen requires it.
func EnsureSetupToken(ctx context.Context, s *store.Store, path string) (string, error) {
	n, err := s.CountUsers(ctx)
	if err != nil || n > 0 {
		_ = os.Remove(path)
		return "", err
	}

	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		return strings.TrimSpace(string(b)), nil
	}

	tok := secrets.RandomToken(18)

	return tok, os.WriteFile(path, []byte(tok+"\n"), 0o600)
}

func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	n, err := s.Store.CountUsers(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, 200, map[string]any{"needsSetup": n == 0, "name": product.Name, "version": product.Version})
}

type setupReq struct {
	Token    string `json:"token"`
	Username string `json:"username"`
	Password string `json:"password"`
	// TOTPSecret and TOTPCode confirm the authenticator app was set up.
	TOTPSecret string `json:"totpSecret"`
	TOTPCode   string `json:"totpCode"`
}

// handleSetupAdmin creates the first admin. Without a TOTP secret it returns
// a fresh one to enroll; the client then resubmits with a code.
func (s *Server) handleSetupAdmin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	n, err := s.Store.CountUsers(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}

	if n > 0 {
		writeErr(w, http.StatusConflict, "setup is already complete")
		return
	}

	var req setupReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	want, _ := os.ReadFile(s.Cfg.SetupTokenPath())
	if len(strings.TrimSpace(string(want))) == 0 ||
		subtle.ConstantTimeCompare([]byte(strings.TrimSpace(string(want))), []byte(strings.TrimSpace(req.Token))) != 1 {
		writeErr(w, http.StatusForbidden, "setup token is wrong: use the one the installer printed (also in "+s.Cfg.SetupTokenPath()+")")
		return
	}

	if err := checkPassword(req.Username, req.Password); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if req.TOTPSecret == "" {
		key, err := totp.Generate(totp.GenerateOpts{Issuer: product.Name, AccountName: req.Username})
		if err != nil {
			s.fail(w, err)
			return
		}

		writeJSON(w, 200, map[string]any{"enroll": true, "totpSecret": key.Secret(), "totpUrl": key.URL()})

		return
	}

	if !totp.Validate(strings.TrimSpace(req.TOTPCode), req.TOTPSecret) {
		writeErr(w, 400, "the authenticator code didn't match; check the time on your phone and try the next code")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), 12)
	if err != nil {
		s.fail(w, err)
		return
	}

	sealed, err := s.Box.Seal(req.TOTPSecret)
	if err != nil {
		s.fail(w, err)
		return
	}

	id, err := s.Store.CreateUser(ctx, store.User{Username: req.Username, PwHash: string(hash), TOTPSecret: sealed, Role: "admin"})
	if err != nil {
		s.fail(w, err)
		return
	}

	_ = os.Remove(s.Cfg.SetupTokenPath())
	s.Store.LogChange(ctx, req.Username, "created first admin")

	if err := s.startSession(w, r, id); err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, 200, map[string]any{"ok": true})
}

func checkPassword(user, pw string) error {
	if strings.TrimSpace(user) == "" {
		return errors.New("username is required")
	}

	if len(pw) < 12 {
		return errors.New("password must be at least 12 characters")
	}

	return nil
}

// login rate limiting: per username and per IP.
var (
	failMu   sync.Mutex
	failures = map[string][]time.Time{}
)

func tooManyFailures(key string) bool {
	failMu.Lock()
	defer failMu.Unlock()

	cut := time.Now().Add(-15 * time.Minute)
	keep := failures[key][:0]

	for _, t := range failures[key] {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}

	failures[key] = keep

	return len(keep) >= 8
}

func recordFailure(key string) {
	failMu.Lock()
	defer failMu.Unlock()

	failures[key] = append(failures[key], time.Now())
}

type loginReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Code     string `json:"code"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	ipKey, userKeyS := "ip:"+r.RemoteAddr, "user:"+req.Username
	if tooManyFailures(ipKey) || tooManyFailures(userKeyS) {
		writeErr(w, http.StatusTooManyRequests, "too many failed sign-ins; wait 15 minutes")
		return
	}

	bad := func() {
		recordFailure(ipKey)
		recordFailure(userKeyS)
		writeErr(w, http.StatusUnauthorized, "wrong username, password or code")
	}

	u, err := s.Store.UserByName(r.Context(), req.Username)
	if err != nil {
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(req.Password)) // equalize timing
		bad()

		return
	}

	if bcrypt.CompareHashAndPassword([]byte(u.PwHash), []byte(req.Password)) != nil {
		bad()
		return
	}

	if u.TOTPSecret != "" {
		sec, err := s.Box.Open(u.TOTPSecret)
		if err != nil {
			s.fail(w, err)
			return
		}

		if strings.TrimSpace(req.Code) == "" {
			writeJSON(w, 200, map[string]any{"needCode": true})
			return
		}

		if !totp.Validate(strings.TrimSpace(req.Code), sec) {
			bad()
			return
		}
	}

	if err := s.startSession(w, r, u.ID); err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	sess := store.Session{
		Token: secrets.RandomToken(32), UserID: userID, CSRF: secrets.RandomToken(24),
		ExpiresAt: time.Now().Add(sessionTTL),
	}

	if err := s.Store.CreateSession(r.Context(), sess); err != nil {
		return err
	}

	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: sess.Token, Path: "/", HttpOnly: true, Secure: r.TLS != nil,
		SameSite: http.SameSiteStrictMode, Expires: sess.ExpiresAt,
	})

	return nil
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.Store.DeleteSession(r.Context(), c.Value)
	}

	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) sessionUser(r *http.Request) (store.User, store.Session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return store.User{}, store.Session{}, false
	}

	sess, err := s.Store.SessionByToken(r.Context(), c.Value)
	if err != nil || time.Now().After(sess.ExpiresAt) {
		return store.User{}, store.Session{}, false
	}

	u, err := s.Store.UserByID(r.Context(), sess.UserID)
	if err != nil {
		return store.User{}, store.Session{}, false
	}

	return u, sess, true
}

// requireAuth checks the session cookie, and the CSRF header on writes.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, sess, ok := s.sessionUser(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "sign in required")
			return
		}

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(sess.CSRF)) != 1 {
				writeErr(w, http.StatusForbidden, "missing or wrong CSRF token; reload the page")
				return
			}
		}

		w.Header().Set("X-CSRF-Token", sess.CSRF)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey, u)))
	})
}

func (s *Server) requireRole(min string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if roleRank[userFrom(r.Context()).Role] < roleRank[min] {
				writeErr(w, http.StatusForbidden, "your role can't do this (needs "+min+")")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	_, sess, _ := s.sessionUser(r)
	writeJSON(w, 200, map[string]any{"user": userFrom(r.Context()), "csrf": sess.CSRF})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}

	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	u := userFrom(r.Context())
	if bcrypt.CompareHashAndPassword([]byte(u.PwHash), []byte(req.Current)) != nil {
		writeErr(w, 400, "current password is wrong")
		return
	}

	if err := checkPassword(u.Username, req.New); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	hash, _ := bcrypt.GenerateFromPassword([]byte(req.New), 12)
	u.PwHash = string(hash)

	if err := s.Store.UpdateUser(r.Context(), u); err != nil {
		s.fail(w, err)
		return
	}

	s.logChange(r, "changed own password")
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	us, err := s.Store.Users(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}

	type out struct {
		store.User
		HasTOTP bool `json:"hasTotp"`
	}

	res := make([]out, 0, len(us))
	for _, u := range us {
		res = append(res, out{User: u, HasTOTP: u.TOTPSecret != ""})
	}

	writeJSON(w, 200, res)
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username   string `json:"username"`
		Password   string `json:"password"`
		Role       string `json:"role"`
		TOTPSecret string `json:"totpSecret"`
		TOTPCode   string `json:"totpCode"`
	}

	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if _, ok := roleRank[req.Role]; !ok {
		writeErr(w, 400, "role must be admin, operator or viewer")
		return
	}

	if err := checkPassword(req.Username, req.Password); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	var sealed string

	if req.TOTPSecret != "" {
		if !totp.Validate(strings.TrimSpace(req.TOTPCode), req.TOTPSecret) {
			writeErr(w, 400, "authenticator code didn't match")
			return
		}

		sealed, _ = s.Box.Seal(req.TOTPSecret)
	} else if req.Role == "admin" {
		key, err := totp.Generate(totp.GenerateOpts{Issuer: product.Name, AccountName: req.Username})
		if err != nil {
			s.fail(w, err)
			return
		}

		writeJSON(w, 200, map[string]any{"enroll": true, "totpSecret": key.Secret(), "totpUrl": key.URL()})

		return
	}

	hash, _ := bcrypt.GenerateFromPassword([]byte(req.Password), 12)

	if _, err := s.Store.CreateUser(r.Context(), store.User{Username: req.Username, PwHash: string(hash), TOTPSecret: sealed, Role: req.Role}); err != nil {
		writeErr(w, 400, "could not create user: "+err.Error())
		return
	}

	s.logChange(r, "created user "+req.Username+" ("+req.Role+")")
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	if id == userFrom(r.Context()).ID {
		writeErr(w, 400, "you can't delete yourself")
		return
	}

	u, err := s.Store.UserByID(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}

	if err := s.Store.DeleteUser(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}

	s.logChange(r, "deleted user "+u.Username)
	writeJSON(w, 200, map[string]any{"ok": true})
}
