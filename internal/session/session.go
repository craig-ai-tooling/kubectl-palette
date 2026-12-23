// Package session stores the login session and keeps it fresh.
//
// The session is an ID token (cluster access) and a refresh token (cluster access renewal
// and the Palette API session). Palette rotates the refresh token on every refresh, so a
// refresh is only safe if the new pair reaches disk before anything else happens. All
// refreshes run under a file lock and re-read the file first, so two concurrent callers
// cannot both spend the same refresh token.
package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/craig-ai-tooling/kubectl-palette/internal/config"
)

// RefreshMargin is the latest an ID token is renewed: this long before it expires. A token
// that carries an iat claim is renewed earlier, at half its life (see Session.RenewAt).
const RefreshMargin = 60 * time.Second

// StaleGrace is the safety margin kept when a cached ID token is used because the refresh
// could not reach Palette.
const StaleGrace = 10 * time.Second

// StaleRecheck is how long a client may cache a token served after a failed renewal before
// it asks again, so a long-running client retries the renewal while Palette is down.
const StaleRecheck = 60 * time.Second

// EarlyConnectTimeout bounds how long a renewal may take to connect while the cached token
// still has more than RefreshMargin left. A dropped connection (VPN off, a firewall) would
// otherwise hold each kubectl call for the HTTP client's 30 seconds although a valid token is
// at hand. It ends with the connection: Palette spends the refresh token when the request
// arrives, so a slow reply is waited for like in any other renewal.
const EarlyConnectTimeout = 10 * time.Second

// ErrNoSession means the user has to log in again.
var ErrNoSession = errors.New("no valid session: run: kubectl palette login")

// ErrSessionGone is returned by a Refresher when the issuer rejects the refresh token.
var ErrSessionGone = errors.New("Palette session expired: run: kubectl palette login")

// errBusy means another process holds the session lock, so it is renewing already.
var errBusy = errors.New("session is being renewed by another process")

// GoneError is ErrSessionGone naming the refresh token the issuer rejected, so a caller can
// tell whether the stored session has been replaced since.
type GoneError struct{ RefreshToken string }

func (e *GoneError) Error() string        { return ErrSessionGone.Error() }
func (e *GoneError) Is(target error) bool { return target == ErrSessionGone }

// Rejected returns the refresh token that err says the issuer rejected.
func Rejected(err error) (string, bool) {
	var g *GoneError
	if errors.As(err, &g) {
		return g.RefreshToken, true
	}
	return "", false
}

// Session is what is persisted.
type Session struct {
	IDToken      string    `json:"id_token"`
	RefreshToken string    `json:"refresh_token"`
	IDExpiry     time.Time `json:"id_expiry"`
}

// Refresher exchanges a refresh token for a new pair. It must return ErrSessionGone
// (possibly wrapped) when the refresh token is no longer valid.
type Refresher interface {
	Refresh(ctx context.Context, refreshToken string) (idToken, newRefreshToken string, err error)
}

// Manager reads and refreshes the stored session.
type Manager struct {
	File      string
	LockPath  string
	Refresher Refresher
	Now       func() time.Time

	connectWait time.Duration // replaces EarlyConnectTimeout in tests
}

func dirOf(p string) string { return filepath.Dir(p) }

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Load reads the session file.
func (m *Manager) Load() (Session, error) {
	var s Session
	b, err := os.ReadFile(m.File)
	if errors.Is(err, fs.ErrNotExist) {
		return s, ErrNoSession
	}
	if err != nil {
		return s, fmt.Errorf("read session: %w", err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("parse session %s: %w", m.File, err)
	}
	if s.RefreshToken == "" && s.IDToken == "" {
		return s, ErrNoSession
	}
	return s, nil
}

// Save persists a session atomically (temp file, fsync, rename), mode 600.
func (m *Manager) Save(s Session) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(m.File, b)
}

// Delete removes the session file under the same lock a refresh holds, so a refresh that
// is in flight finishes first and cannot save a fresh session after Delete returns. The
// lock file stays: unlinking it would let a waiter lock a different inode.
func (m *Manager) Delete() error {
	lk, err := LockFile(m.LockPath)
	if err != nil {
		return fmt.Errorf("lock session: %w", err)
	}
	defer lk.Unlock()
	_ = os.Remove(m.retryFile())
	if err := os.Remove(m.File); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// RenewAt is when the ID token is renewed. Renewal needs Palette, so it starts half way
// through the token's life: if Palette is unreachable then, the cached token keeps kubectl
// working for the other half instead of the last minute only. A token without an iat claim
// is renewed RefreshMargin before it expires.
func (s Session) RenewAt() time.Time {
	last := s.IDExpiry.Add(-RefreshMargin)
	iat, err := issuedAt(s.IDToken)
	if err != nil || !iat.Before(s.IDExpiry) {
		return last
	}
	if half := iat.Add(s.IDExpiry.Sub(iat) / 2); half.Before(last) {
		return half
	}
	return last
}

func (s Session) fresh(now time.Time) bool {
	return s.IDToken != "" && now.Before(s.RenewAt())
}

// IDToken returns a valid ID token and the time until which a client may cache it: its
// renewal time (RenewAt), not its expiry, so a long-running client that caches the exec
// credential also comes back at half life. A token served after a failed renewal may be
// cached for StaleRecheck at most. With a fresh cached token it makes no network call and
// takes no lock.
func (m *Manager) IDToken(ctx context.Context) (string, time.Time, error) {
	s, err := m.Load()
	if err != nil {
		return "", time.Time{}, err
	}
	if s.fresh(m.now()) {
		return s.IDToken, s.cacheUntil(m.now()), nil
	}
	cached := s
	if m.now().Before(cached.IDExpiry.Add(-RefreshMargin)) {
		return m.renewEarly(ctx, cached)
	}
	s, err = m.refresh(ctx, "", false)
	if err != nil {
		// Palette could not be reached. A cached token that is still valid keeps kubectl
		// working until it expires. A rejected session or an expired token is an error.
		if !errors.Is(err, ErrSessionGone) && !errors.Is(err, ErrNoSession) &&
			cached.IDToken != "" && m.now().Add(StaleGrace).Before(cached.IDExpiry) {
			return cached.IDToken, cached.recheckAt(m.now()), nil
		}
		return "", time.Time{}, err
	}
	return s.IDToken, s.cacheUntil(m.now()), nil
}

// renewEarly renews a token that is past half its life and still valid. The cached token is
// good enough, so nothing that goes wrong here fails or holds up the call: another process
// that is renewing is not waited for, connecting is bounded, and after a failure no call
// tries again for StaleRecheck. A rejected session surfaces in the token's last minute, as it
// did before early renewal.
func (m *Manager) renewEarly(ctx context.Context, cached Session) (string, time.Time, error) {
	stale := func() (string, time.Time, error) {
		return cached.IDToken, cached.recheckAt(m.now()), nil
	}
	if m.failedRecently() {
		return stale()
	}
	s, err := m.refresh(ctx, "", true)
	switch {
	case errors.Is(err, errBusy):
		return stale()
	case errors.Is(err, ErrNoSession):
		return "", time.Time{}, err // logged out meanwhile
	case err != nil:
		if ctx.Err() == nil {
			_ = config.WriteFileAtomic(m.retryFile(), []byte(m.now().UTC().Format(time.RFC3339)+"\n"))
		}
		return stale()
	}
	return s.IDToken, s.cacheUntil(m.now()), nil
}

// retryFile holds the time of the last failed early renewal.
func (m *Manager) retryFile() string { return m.File + ".retry" }

func (m *Manager) failedRecently() bool {
	b, err := os.ReadFile(m.retryFile())
	if err != nil {
		return false
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	since := m.now().Sub(at)
	return err == nil && since >= 0 && since < StaleRecheck
}

// recheckAt is how long a client may cache a token whose renewal did not happen.
func (s Session) recheckAt(now time.Time) time.Time {
	until := now.Add(StaleRecheck)
	if last := s.IDExpiry.Add(-StaleGrace); until.After(last) {
		return last
	}
	return until
}

// cacheUntil is RenewAt, or the expiry when RenewAt has already passed (a token issued with
// less than RefreshMargin left).
func (s Session) cacheUntil(now time.Time) time.Time {
	if t := s.RenewAt(); t.After(now) {
		return t
	}
	return s.IDExpiry
}

// APIToken returns the refresh token, which is the Palette API session. It does not call
// the network.
func (m *Manager) APIToken() (string, error) {
	s, err := m.Load()
	if err != nil {
		return "", err
	}
	if s.RefreshToken == "" {
		return "", ErrNoSession
	}
	return s.RefreshToken, nil
}

// RefreshAfterReject renews the session after the API rejected rejected. If another process
// already rotated the token, it returns the stored pair without spending it again.
func (m *Manager) RefreshAfterReject(ctx context.Context, rejected string) (string, error) {
	s, err := m.refresh(ctx, rejected, false)
	if err != nil {
		return "", err
	}
	return s.RefreshToken, nil
}

// refresh renews the session under the file lock. If staleRefresh is set and the stored
// refresh token differs, someone else already refreshed and nothing is spent. early is for a
// renewal the caller can do without: a lock another process holds gives errBusy instead of
// waiting, and an issuer that does not answer the connection is given up on soon.
func (m *Manager) refresh(ctx context.Context, staleRefresh string, early bool) (Session, error) {
	if m.Refresher == nil {
		return Session{}, ErrNoSession
	}
	lock := LockFile
	if early {
		lock = TryLockFile
	}
	lk, err := lock(m.LockPath)
	if err != nil {
		return Session{}, fmt.Errorf("lock session: %w", err)
	}
	if lk == nil {
		return Session{}, errBusy
	}
	defer lk.Unlock()

	s, err := m.Load()
	if err != nil {
		return s, err
	}
	if staleRefresh != "" {
		if s.RefreshToken != staleRefresh {
			return s, nil
		}
	} else if s.fresh(m.now()) {
		return s, nil
	}
	if s.RefreshToken == "" {
		return s, ErrNoSession
	}
	if err := ctx.Err(); err != nil {
		return s, err
	}
	rctx, done := shielded(ctx, interruptGrace)
	defer done()
	if early {
		wait := m.connectWait
		if wait == 0 {
			wait = EarlyConnectTimeout
		}
		var stop func()
		rctx, stop = untilConnected(rctx, wait)
		defer stop()
	}
	id, rt, err := m.Refresher.Refresh(rctx, s.RefreshToken)
	if err != nil {
		if errors.Is(err, ErrSessionGone) {
			return s, &GoneError{RefreshToken: s.RefreshToken}
		}
		return s, fmt.Errorf("refresh session: %w", err)
	}
	if rt == "" {
		rt = s.RefreshToken
	}
	exp, err := Expiry(id)
	if err != nil {
		return s, fmt.Errorf("refresh session: %w", err)
	}
	ns := Session{IDToken: id, RefreshToken: rt, IDExpiry: exp}
	// Persist before anything uses the new tokens: the old refresh token is spent.
	if err := m.Save(ns); err != nil {
		return s, fmt.Errorf("persist refreshed session (log in again if this repeats): %w", err)
	}
	return ns, nil
}

// interruptGrace is how long a refresh that has started may run on after Ctrl-C.
const interruptGrace = 5 * time.Second

// shielded returns a context that outlives ctx by grace. Palette spends the refresh token
// when the request arrives, so dropping the reply on Ctrl-C (kubectl and this process get the
// signal together) would leave a spent token on disk and force a new browser login. A
// deadline of ctx still holds.
func shielded(ctx context.Context, grace time.Duration) (context.Context, func()) {
	base := context.WithoutCancel(ctx)
	var out context.Context
	var cancel context.CancelFunc
	if d, ok := ctx.Deadline(); ok {
		out, cancel = context.WithDeadline(base, d)
	} else {
		out, cancel = context.WithCancel(base)
	}
	stop := context.AfterFunc(ctx, func() {
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-t.C:
			cancel()
		case <-out.Done():
		}
	})
	return out, func() { stop(); cancel() }
}

// untilConnected returns a context that ends after limit unless an HTTP request made with it
// has a connection by then. Before that nothing was sent, so nothing is lost by giving up.
func untilConnected(ctx context.Context, limit time.Duration) (context.Context, func()) {
	out, cancel := context.WithCancel(ctx)
	t := time.AfterFunc(limit, cancel)
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { t.Stop() }}
	return httptrace.WithClientTrace(out, trace), func() { t.Stop(); cancel() }
}

// Identity reads the email and groups claims of a JWT without verifying it. These are what
// a cluster's API server uses as the user name and groups.
func Identity(jwt string) (email string, groups []string, err error) {
	raw, err := claims(jwt)
	if err != nil {
		return "", nil, err
	}
	var c struct {
		Email  string   `json:"email"`
		Groups []string `json:"groups"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return "", nil, fmt.Errorf("parse token claims: %w", err)
	}
	return c.Email, c.Groups, nil
}

// Expiry reads the exp claim of a JWT without verifying it.
func Expiry(jwt string) (time.Time, error) {
	raw, err := claims(jwt)
	if err != nil {
		return time.Time{}, err
	}
	var c struct {
		Exp float64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &c); err != nil || c.Exp == 0 {
		return time.Time{}, errors.New("token has no exp claim")
	}
	return time.Unix(int64(c.Exp), 0).UTC(), nil
}

// issuedAt reads the iat claim of a JWT without verifying it.
func issuedAt(jwt string) (time.Time, error) {
	raw, err := claims(jwt)
	if err != nil {
		return time.Time{}, err
	}
	var c struct {
		Iat float64 `json:"iat"`
	}
	if err := json.Unmarshal(raw, &c); err != nil || c.Iat == 0 {
		return time.Time{}, errors.New("token has no iat claim")
	}
	return time.Unix(int64(c.Iat), 0).UTC(), nil
}

// claims returns the decoded payload of a JWT.
func claims(jwt string) ([]byte, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, errors.New("token is not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, fmt.Errorf("decode token claims: %w", err)
	}
	return raw, nil
}
