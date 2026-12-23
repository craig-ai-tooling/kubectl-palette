package session

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func jwt(exp time.Time, tag string) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	p := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d,"tag":%q}`, exp.Unix(), tag)))
	return h + "." + p + ".sig"
}

type fakeRefresher struct {
	calls   atomic.Int32
	mu      sync.Mutex
	current string // the only refresh token the "server" still accepts
	n       int
	now     time.Time
	err     error
	iat     bool // issue tokens with an iat claim of now
}

func (f *fakeRefresher) Refresh(_ context.Context, rt string) (string, string, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", "", f.err
	}
	if rt != f.current {
		return "", "", ErrSessionGone
	}
	f.n++
	f.current = fmt.Sprintf("rt-%d", f.n)
	time.Sleep(20 * time.Millisecond)
	if f.iat {
		return jwtIat(f.now, f.now.Add(time.Hour)), f.current, nil
	}
	return jwt(f.now.Add(time.Hour), fmt.Sprint(f.n)), f.current, nil
}

func newMgr(t *testing.T, r Refresher, now time.Time) *Manager {
	dir := t.TempDir()
	return &Manager{File: filepath.Join(dir, "s.json"), LockPath: filepath.Join(dir, "s.lock"), Refresher: r, Now: func() time.Time { return now }}
}

func TestFreshTokenNoRefresh(t *testing.T) {
	now := time.Now()
	fr := &fakeRefresher{now: now}
	m := newMgr(t, fr, now)
	id := jwt(now.Add(30*time.Minute), "a")
	if err := m.Save(Session{IDToken: id, RefreshToken: "rt-0", IDExpiry: now.Add(30 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	got, _, err := m.IDToken(context.Background())
	if err != nil || got != id {
		t.Fatalf("got %q err %v", got, err)
	}
	if fr.calls.Load() != 0 {
		t.Fatal("fresh token must not refresh")
	}
}

func TestRefreshRotationPersisted(t *testing.T) {
	now := time.Now()
	fr := &fakeRefresher{now: now, current: "rt-0"}
	m := newMgr(t, fr, now)
	// within the 60 s margin
	m.Save(Session{IDToken: jwt(now.Add(30*time.Second), "old"), RefreshToken: "rt-0", IDExpiry: now.Add(30 * time.Second)})
	id, exp, err := m.IDToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if exp.Before(now.Add(50 * time.Minute)) {
		t.Fatalf("expiry not advanced: %v", exp)
	}
	s, _ := m.Load()
	if s.IDToken != id || s.RefreshToken != "rt-1" {
		t.Fatalf("rotated pair not persisted: %+v", s)
	}
	fi, _ := os.Stat(m.File)
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 { // Windows has no mode bits
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
}

func TestConcurrentRefreshSpendsTokenOnce(t *testing.T) {
	now := time.Now()
	fr := &fakeRefresher{now: now, current: "rt-0"}
	m := newMgr(t, fr, now)
	m.Save(Session{IDToken: jwt(now.Add(-time.Minute), "old"), RefreshToken: "rt-0", IDExpiry: now.Add(-time.Minute)})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// separate managers share only the files, like separate processes
			mm := &Manager{File: m.File, LockPath: m.LockPath, Refresher: fr, Now: m.Now}
			_, _, err := mm.IDToken(context.Background())
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent caller failed: %v", err)
		}
	}
	if fr.calls.Load() != 1 {
		t.Fatalf("refresh token spent %d times, want 1", fr.calls.Load())
	}
}

func TestSessionGone(t *testing.T) {
	now := time.Now()
	fr := &fakeRefresher{now: now, current: "other"}
	m := newMgr(t, fr, now)
	m.Save(Session{IDToken: jwt(now.Add(-time.Minute), "old"), RefreshToken: "rt-0", IDExpiry: now.Add(-time.Minute)})
	if _, _, err := m.IDToken(context.Background()); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("err = %v", err)
	}
	// a rejected refresh must not destroy the stored session
	if s, err := m.Load(); err != nil || s.RefreshToken != "rt-0" {
		t.Fatalf("session was altered: %+v %v", s, err)
	}
}

func TestNoSession(t *testing.T) {
	m := newMgr(t, &fakeRefresher{}, time.Now())
	if _, _, err := m.IDToken(context.Background()); !errors.Is(err, ErrNoSession) {
		t.Fatalf("err = %v", err)
	}
}

func TestRefreshAfterRejectSkipsWhenAlreadyRotated(t *testing.T) {
	now := time.Now()
	fr := &fakeRefresher{now: now, current: "rt-9"}
	m := newMgr(t, fr, now)
	m.Save(Session{IDToken: jwt(now.Add(time.Hour), "a"), RefreshToken: "rt-9", IDExpiry: now.Add(time.Hour)})
	got, err := m.RefreshAfterReject(context.Background(), "rt-8")
	if err != nil || got != "rt-9" || fr.calls.Load() != 0 {
		t.Fatalf("got %q err %v calls %d", got, err, fr.calls.Load())
	}
	got, err = m.RefreshAfterReject(context.Background(), "rt-9")
	if err != nil || got != "rt-10" && got != "rt-1" {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestExpiry(t *testing.T) {
	for _, tc := range []struct {
		name, tok string
		ok        bool
	}{{"valid", jwt(time.Now().Add(time.Hour), "x"), true}, {"not jwt", "abc", false}, {"bad b64", "a.!!.c", false}} {
		_, err := Expiry(tc.tok)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err %v", tc.name, err)
		}
	}
}

// Logout must wait for an in-flight refresh and win: the refresh may not save a session
// after Delete has returned.
func TestDeleteWaitsForRefreshAndWins(t *testing.T) {
	now := time.Now()
	gate := make(chan struct{})
	started := make(chan struct{})
	r := &blockingRefresher{now: now, gate: gate, started: started}
	m := newMgr(t, r, now)
	if err := m.Save(Session{IDToken: jwt(now.Add(-time.Hour), "old"), RefreshToken: "rt-0", IDExpiry: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	refreshDone := make(chan error, 1)
	go func() { _, _, err := m.IDToken(context.Background()); refreshDone <- err }()
	<-started
	deleteDone := make(chan error, 1)
	go func() { deleteDone <- m.Delete() }()
	select {
	case <-deleteDone:
		t.Fatal("Delete returned while a refresh held the lock")
	case <-time.After(100 * time.Millisecond):
	}
	close(gate)
	if err := <-refreshDone; err != nil {
		t.Fatal(err)
	}
	if err := <-deleteDone; err != nil {
		t.Fatal(err)
	}
	if _, err := m.Load(); !errors.Is(err, ErrNoSession) {
		t.Fatalf("a refresh resurrected the session after logout: %v", err)
	}
}

// A refresh that starts after Delete must find no session and save nothing.
func TestRefreshAfterDeleteSavesNothing(t *testing.T) {
	now := time.Now()
	fr := &fakeRefresher{now: now, current: "rt-0"}
	m := newMgr(t, fr, now)
	m.Save(Session{IDToken: jwt(now.Add(-time.Hour), "old"), RefreshToken: "rt-0", IDExpiry: now.Add(-time.Hour)})
	if err := m.Delete(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.IDToken(context.Background()); !errors.Is(err, ErrNoSession) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(m.File); err == nil {
		t.Fatal("session file recreated")
	}
}

// Ctrl-C while the issuer handles a refresh: the refresh token is spent by then, so the new
// pair must still reach the disk.
func TestInterruptedRefreshStillPersists(t *testing.T) {
	now := time.Now()
	r := &ctxRefresher{now: now, started: make(chan struct{}), hold: 50 * time.Millisecond}
	m := newMgr(t, r, now)
	if err := m.Save(Session{IDToken: jwt(now.Add(-time.Hour), "old"), RefreshToken: "rt-0", IDExpiry: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-r.started; cancel() }()
	if _, _, err := m.IDToken(ctx); err != nil {
		t.Fatalf("interrupted refresh failed: %v", err)
	}
	if s, err := m.Load(); err != nil || s.RefreshToken != "rt-1" {
		t.Fatalf("new pair not saved: %+v %v", s, err)
	}
	// An interrupt before the refresh starts spends nothing.
	if err := m.Save(Session{IDToken: jwt(now.Add(-time.Hour), "old"), RefreshToken: "rt-0", IDExpiry: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	r.calls = 0
	if _, _, err := m.IDToken(ctx); !errors.Is(err, context.Canceled) || r.calls != 0 {
		t.Fatalf("err %v calls %d, want a cancelled call that spends nothing", err, r.calls)
	}
}

// The issuer never answers: the interrupt ends the wait after the grace period.
func TestShieldedContextEndsAfterGrace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	out, done := shielded(ctx, 30*time.Millisecond)
	defer done()
	cancel()
	if out.Err() != nil {
		t.Fatal("cancelled at once")
	}
	select {
	case <-out.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("still running long after the grace period")
	}
}

func TestShieldedContextKeepsTheDeadline(t *testing.T) {
	want := time.Now().Add(time.Hour)
	ctx, cancel := context.WithDeadline(context.Background(), want)
	defer cancel()
	out, done := shielded(ctx, time.Second)
	defer done()
	if got, ok := out.Deadline(); !ok || !got.Equal(want) {
		t.Fatalf("deadline %v %v, want %v", got, ok, want)
	}
}

// ctxRefresher answers after hold unless its context ends first, like an HTTP request.
type ctxRefresher struct {
	now     time.Time
	started chan struct{}
	hold    time.Duration
	calls   int
}

func (r *ctxRefresher) Refresh(ctx context.Context, _ string) (string, string, error) {
	r.calls++
	close(r.started)
	select {
	case <-ctx.Done():
		return "", "", ctx.Err()
	case <-time.After(r.hold):
		return jwt(r.now.Add(time.Hour), "new"), "rt-1", nil
	}
}

func TestLockFileExcludes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d", "x.lock")
	a, err := LockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := TryLockFile(path); err != nil || b != nil {
		t.Fatalf("second lock while the first is held: %v, %v", b, err)
	}
	got := make(chan error, 1)
	go func() {
		b, err := LockFile(path)
		if err == nil {
			b.Unlock()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("LockFile returned while the lock was held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	a.Unlock()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never got the released lock")
	}
	c, err := TryLockFile(path)
	if err != nil || c == nil {
		t.Fatalf("free lock not taken: %v, %v", c, err)
	}
	c.Unlock()
}

type blockingRefresher struct {
	now           time.Time
	gate, started chan struct{}
}

func (b *blockingRefresher) Refresh(_ context.Context, _ string) (string, string, error) {
	close(b.started)
	<-b.gate
	return jwt(b.now.Add(time.Hour), "new"), "rt-1", nil
}

func staleSetup(t *testing.T, left time.Duration, err error) (*Manager, *fakeRefresher, string) {
	now := time.Now()
	fr := &fakeRefresher{now: now, current: "rt-0", err: err}
	m := newMgr(t, fr, now)
	id := jwt(now.Add(left), "old")
	if e := m.Save(Session{IDToken: id, RefreshToken: "rt-0", IDExpiry: now.Add(left)}); e != nil {
		t.Fatal(e)
	}
	return m, fr, id
}

func TestRefreshNetworkErrorInsideMarginUsesCachedToken(t *testing.T) {
	m, fr, id := staleSetup(t, 30*time.Second, errors.New("dial tcp: connection refused"))
	got, exp, err := m.IDToken(context.Background())
	if err != nil || got != id {
		t.Fatalf("got %q err %v", got, err)
	}
	if exp.IsZero() || fr.calls.Load() != 1 {
		t.Fatalf("exp %v calls %d", exp, fr.calls.Load())
	}
}

func TestRefreshNetworkErrorAfterExpiryFails(t *testing.T) {
	m, _, _ := staleSetup(t, -time.Minute, errors.New("dial tcp: connection refused"))
	if _, _, err := m.IDToken(context.Background()); err == nil {
		t.Fatal("expired token must return the error")
	}
}

func TestRefreshNetworkErrorInsideSafetyMarginFails(t *testing.T) {
	m, _, _ := staleSetup(t, 5*time.Second, errors.New("timeout"))
	if _, _, err := m.IDToken(context.Background()); err == nil {
		t.Fatal("token inside the 10 s safety margin must return the error")
	}
}

func TestRefreshSessionGoneInsideMarginFails(t *testing.T) {
	m, _, _ := staleSetup(t, 30*time.Second, ErrSessionGone)
	_, _, err := m.IDToken(context.Background())
	if !errors.Is(err, ErrSessionGone) {
		t.Fatalf("got %v", err)
	}
}

func TestSuccessfulRefreshStillReplacesToken(t *testing.T) {
	m, _, old := staleSetup(t, 30*time.Second, nil)
	got, _, err := m.IDToken(context.Background())
	if err != nil || got == old {
		t.Fatalf("token not replaced: %v", err)
	}
}

func TestRejectedNamesTheSpentRefreshToken(t *testing.T) {
	m, _, _ := staleSetup(t, -time.Minute, ErrSessionGone)
	_, _, err := m.IDToken(context.Background())
	rt, ok := Rejected(err)
	if !errors.Is(err, ErrSessionGone) || !ok || rt == "" {
		t.Fatalf("%v %q %v", err, rt, ok)
	}
	if s, _ := m.Load(); s.RefreshToken != rt {
		t.Fatalf("rejected %q, stored %q", rt, s.RefreshToken)
	}
}

func TestIdentity(t *testing.T) {
	enc := base64.RawURLEncoding
	tok := func(claims string) string { return "h." + enc.EncodeToString([]byte(claims)) + ".s" }
	for _, tc := range []struct {
		name, jwt, email string
		groups           int
		bad              bool
	}{
		{"email and groups", tok(`{"email":"a@b.c","groups":["x","y"]}`), "a@b.c", 2, false},
		{"no groups", tok(`{"email":"a@b.c"}`), "a@b.c", 0, false},
		{"not a jwt", "opaque", "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			email, groups, err := Identity(tc.jwt)
			if (err != nil) != tc.bad || email != tc.email || len(groups) != tc.groups {
				t.Fatalf("Identity = %q %v %v", email, groups, err)
			}
		})
	}
}

func jwtIat(iat, exp time.Time) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	p := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"iat":%d,"exp":%d}`, iat.Unix(), exp.Unix())))
	return h + "." + p + ".sig"
}

func TestRenewAt(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	exp := now.Add(time.Hour)
	for _, tc := range []struct {
		name string
		id   string
		want time.Time
	}{
		{"half of a 60 minute token", jwtIat(now, exp), now.Add(30 * time.Minute)},
		{"no iat: last minute", jwt(exp, "x"), exp.Add(-RefreshMargin)},
		{"short token: never later than the margin", jwtIat(exp.Add(-90*time.Second), exp), exp.Add(-RefreshMargin)},
		{"iat after exp: last minute", jwtIat(exp.Add(time.Minute), exp), exp.Add(-RefreshMargin)},
		{"not a jwt: last minute", "opaque", exp.Add(-RefreshMargin)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Session{IDToken: tc.id, IDExpiry: exp}).RenewAt(); !got.Equal(tc.want) {
				t.Fatalf("RenewAt = %v, want %v", got, tc.want)
			}
		})
	}
}

// A token past half its life is renewed; before half it is served from the file.
func TestRenewAtHalfLife(t *testing.T) {
	iat := time.Now().Add(-time.Hour)
	exp := iat.Add(time.Hour + 20*time.Minute)
	for _, tc := range []struct {
		name    string
		now     time.Time
		calls   int32
		renewed bool
	}{
		{"first half: cached", iat.Add(30 * time.Minute), 0, false},
		{"second half: renewed", iat.Add(50 * time.Minute), 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRefresher{now: tc.now, current: "rt-0"}
			m := newMgr(t, fr, tc.now)
			id := jwtIat(iat, exp)
			if err := m.Save(Session{IDToken: id, RefreshToken: "rt-0", IDExpiry: exp}); err != nil {
				t.Fatal(err)
			}
			got, _, err := m.IDToken(context.Background())
			if err != nil || fr.calls.Load() != tc.calls || (got != id) != tc.renewed {
				t.Fatalf("got %q err %v calls %d", got, err, fr.calls.Load())
			}
		})
	}
}

// Palette unreachable at the early renewal: the cached token is still served. The next calls
// do not try again until StaleRecheck has passed.
func TestEarlyRenewalNetworkErrorKeepsCachedToken(t *testing.T) {
	now := time.Now()
	fr := &fakeRefresher{now: now, current: "rt-0", err: errors.New("dial tcp: connection refused")}
	m := newMgr(t, fr, now)
	id := jwtIat(now.Add(-40*time.Minute), now.Add(20*time.Minute))
	if err := m.Save(Session{IDToken: id, RefreshToken: "rt-0", IDExpiry: now.Add(20 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		after time.Duration
		calls int32
	}{{0, 1}, {time.Second, 1}, {StaleRecheck - time.Second, 1}, {StaleRecheck + time.Second, 2}} {
		m.Now = func() time.Time { return now.Add(tc.after) }
		got, _, err := m.IDToken(context.Background())
		if err != nil || got != id || fr.calls.Load() != tc.calls {
			t.Fatalf("call %d: got %q err %v calls %d, want %d", i, got, err, fr.calls.Load(), tc.calls)
		}
	}
	if s, _ := m.Load(); s.RefreshToken != "rt-0" || s.IDToken != id {
		t.Fatalf("failed renewal changed the session: %+v", s)
	}
}

// A rejected session does not fail a call whose token is still good. It fails in the last
// minute, when there is nothing left to serve.
func TestEarlyRenewalRejectedKeepsCachedToken(t *testing.T) {
	now := time.Now()
	fr := &fakeRefresher{now: now, current: "other"}
	m := newMgr(t, fr, now)
	id := jwtIat(now.Add(-40*time.Minute), now.Add(20*time.Minute))
	if err := m.Save(Session{IDToken: id, RefreshToken: "rt-0", IDExpiry: now.Add(20 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := m.IDToken(context.Background()); err != nil || got != id {
		t.Fatalf("got %q err %v", got, err)
	}
	m.Now = func() time.Time { return now.Add(19*time.Minute + 30*time.Second) }
	if _, _, err := m.IDToken(context.Background()); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("last minute: err %v, want ErrSessionGone", err)
	}
}

// Another process is renewing: a call with a good token does not wait for it.
func TestEarlyRenewalDoesNotWaitForTheLock(t *testing.T) {
	now := time.Now()
	fr := &fakeRefresher{now: now, current: "rt-0"}
	m := newMgr(t, fr, now)
	id := jwtIat(now.Add(-40*time.Minute), now.Add(20*time.Minute))
	if err := m.Save(Session{IDToken: id, RefreshToken: "rt-0", IDExpiry: now.Add(20 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	lk, err := LockFile(m.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Unlock()
	done := make(chan error, 1)
	go func() {
		got, _, err := m.IDToken(context.Background())
		if err == nil && got != id {
			err = fmt.Errorf("got %q", got)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waited for the lock although the token is good")
	}
	if fr.calls.Load() != 0 {
		t.Fatal("renewed without the lock")
	}
}

// Palette does not answer the connection: the early renewal gives up soon and the cached
// token is served.
func TestEarlyRenewalConnectIsBounded(t *testing.T) {
	now := time.Now()
	r := refresherFunc(func(ctx context.Context, _ string) (string, string, error) {
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(10 * time.Second):
			return "", "", errors.New("the wait for a connection was not bounded")
		}
	})
	m := newMgr(t, r, now)
	m.connectWait = 20 * time.Millisecond
	id := jwtIat(now.Add(-40*time.Minute), now.Add(20*time.Minute))
	if err := m.Save(Session{IDToken: id, RefreshToken: "rt-0", IDExpiry: now.Add(20 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, _, err := m.IDToken(context.Background())
	if err != nil || got != id {
		t.Fatalf("got %q err %v", got, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("held the call for %v", took)
	}
}

// Palette has the request, and with it the old refresh token, but replies late. The reply
// holds the only refresh token that still works, so the early renewal waits for it.
func TestEarlyRenewalKeepsASlowReply(t *testing.T) {
	now := time.Now()
	id := jwtIat(now, now.Add(time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, id)
	}))
	defer srv.Close()
	r := refresherFunc(func(ctx context.Context, rt string) (string, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(rt))
		if err != nil {
			return "", "", err
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			return "", "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return string(b), "rt-1", err
	})
	m := newMgr(t, r, now)
	m.connectWait = 100 * time.Millisecond
	old := jwtIat(now.Add(-40*time.Minute), now.Add(20*time.Minute))
	if err := m.Save(Session{IDToken: old, RefreshToken: "rt-0", IDExpiry: now.Add(20 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := m.IDToken(context.Background()); err != nil || got != id {
		t.Fatalf("got the old token: %v, err %v", got == old, err)
	}
	if s, _ := m.Load(); s.RefreshToken != "rt-1" {
		t.Fatalf("the new refresh token was lost, disk has %q", s.RefreshToken)
	}
}

type refresherFunc func(context.Context, string) (string, string, error)

func (f refresherFunc) Refresh(ctx context.Context, rt string) (string, string, error) {
	return f(ctx, rt)
}

// A lock path longer than Windows' MAX_PATH (260), as in a redirected profile, still locks.
func TestLockLongPath(t *testing.T) {
	dir := t.TempDir()
	for len(dir) < 300 {
		dir = filepath.Join(dir, strings.Repeat("d", 40))
	}
	p := filepath.Join(dir, "session.lock")
	lk, err := LockFile(p)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Unlock()
	if second, err := TryLockFile(p); err != nil || second != nil {
		t.Fatalf("second lock %v, err %v: want held", second, err)
	}
}

// The time IDToken returns is how long a client may cache the credential: the renewal time
// for a fresh or renewed token, a short recheck after a failed renewal.
func TestIDTokenCacheUntil(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, tc := range []struct {
		name      string
		iat, exp  time.Time
		refreshEr error
		want      time.Time
	}{
		{"fresh: renewal time", now.Add(-10 * time.Minute), now.Add(50 * time.Minute), nil, now.Add(20 * time.Minute)},
		{"renewed: the new token's renewal time", now.Add(-40 * time.Minute), now.Add(20 * time.Minute), nil, now.Add(30 * time.Minute)},
		{"renewal failed: recheck in a minute", now.Add(-40 * time.Minute), now.Add(20 * time.Minute), errors.New("dial tcp: refused"), now.Add(StaleRecheck)},
		{"renewal failed near expiry: the safety cutoff", now.Add(-59*time.Minute - 30*time.Second), now.Add(30 * time.Second), errors.New("timeout"), now.Add(30*time.Second - StaleGrace)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRefresher{now: now, current: "rt-0", err: tc.refreshEr}
			fr.iat = true
			m := newMgr(t, fr, now)
			if err := m.Save(Session{IDToken: jwtIat(tc.iat, tc.exp), RefreshToken: "rt-0", IDExpiry: tc.exp}); err != nil {
				t.Fatal(err)
			}
			_, until, err := m.IDToken(context.Background())
			if err != nil || !until.Equal(tc.want) {
				t.Fatalf("until %v err %v, want %v", until, err, tc.want)
			}
		})
	}
}
