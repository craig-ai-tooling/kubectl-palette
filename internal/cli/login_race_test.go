package cli

import (
	"context"
	"testing"
	"time"

	"github.com/craig-ai-tooling/kubectl-palette/internal/config"
	"github.com/craig-ai-tooling/kubectl-palette/internal/oidc"
	"github.com/craig-ai-tooling/kubectl-palette/internal/session"
)

// A refresh of the previous session is in flight while a new login finishes. The login waits
// for it, so the previous session cannot be written over the new one.
func TestLoginWaitsForRefreshInFlight(t *testing.T) {
	h := newHarness(t, time.Now().Add(time.Hour))
	exp := time.Now().Add(time.Hour)
	h.a.Login = func(_ context.Context, o oidc.LoginOptions) (session.Session, config.Config, error) {
		return session.Session{IDToken: jwtExp(exp, "login"), RefreshToken: "rt-0-login", IDExpiry: exp}, o.Cfg, nil
	}
	m := h.a.sessionMgr() // paths of the default entry
	lk, err := session.LockFile(m.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { code, _, _ := h.run("login", "--no-browser", "--no-contexts"); done <- code }()
	select {
	case code := <-done:
		t.Fatalf("login finished (exit %d) while a refresh held the session lock", code)
	case <-time.After(200 * time.Millisecond):
	}
	// The refresh writes its pair, then lets go.
	if err := m.Save(session.Session{IDToken: jwtExp(exp, "previous"), RefreshToken: "rt-0-previous", IDExpiry: exp}); err != nil {
		t.Fatal(err)
	}
	lk.Unlock()
	if code := <-done; code != 0 {
		t.Fatalf("login exit %d: %s", code, h.errb.String())
	}
	if s, err := m.Load(); err != nil || s.RefreshToken != "rt-0-login" {
		t.Fatalf("session %+v err %v, want the login's", s, err)
	}
}
