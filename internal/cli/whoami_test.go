package cli

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/craig-ai-tooling/kubectl-palette/internal/index"
	"github.com/craig-ai-tooling/kubectl-palette/internal/session"
)

const whoamiMe = `{"spec":{"emailId":"dev@acme.test","firstName":"Dee","lastName":"Veloper","roles":[{"uid":"r1"}]},
"status":{"tenant":{"orgName":"acme","tenantUid":"aaaaaaaaaaaaaaaaaaaaaaaa"},
"tenantPermissions":{"tenant":[]},"projectPermissions":{"p1":["cluster.get"],"p2":["cluster.get"]}}}`

func jwtClaims(claims string) string {
	e := base64.RawURLEncoding
	return e.EncodeToString([]byte(`{"alg":"none"}`)) + "." + e.EncodeToString([]byte(claims)) + ".sig"
}

// whoamiEntry saves an entry "acme" whose API accepts only the refresh token rt and whose
// token endpoint refuses every renewal. It returns the count of /v1/users/me calls.
func whoamiEntry(t *testing.T, h *harness, rt string, accept bool) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
		case r.URL.Path != "/v1/users/me":
			http.NotFound(w, r)
		case !accept || r.Header.Get("Authorization") != rt:
			calls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			calls.Add(1)
			fmt.Fprint(w, whoamiMe)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := h.namedCfg("acme")
	cfg.APIURL, cfg.TokenURL = srv.URL, srv.URL+"/token"
	h.addEntry(t, "acme", cfg, rt, "acme")
	p := h.a.Paths.Root().ForTenant("acme")
	m := &session.Manager{File: p.SessionFile(), LockPath: p.SessionLock()}
	exp := time.Now().Add(time.Hour)
	id := jwtClaims(fmt.Sprintf(`{"exp":%d,"email":"dev@acme.test","groups":["team-a","viewers"]}`, exp.Unix()))
	if err := m.Save(session.Session{IDToken: id, RefreshToken: rt, IDExpiry: exp}); err != nil {
		t.Fatal(err)
	}
	return &calls
}

func TestWhoamiShowsUserTokenIdentityAndIndex(t *testing.T) {
	h := newHarness(t, time.Now().Add(time.Hour))
	rt := jwtClaims(fmt.Sprintf(`{"exp":%d,"secret":"REFRESH-SECRET"}`, time.Now().Add(2*time.Hour).Unix()))
	calls := whoamiEntry(t, h, rt, true)
	p := h.a.Paths.Root().ForTenant("acme")
	idx := &index.Index{UpdatedAt: time.Now().Add(-3 * time.Hour), Clusters: []index.Cluster{{Name: "a", UID: "u1"}, {Name: "b", UID: "u2"}}}
	if err := idx.Save(p.IndexFile()); err != nil {
		t.Fatal(err)
	}

	code, out, e := h.run("whoami", "--tenant", "acme")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, e)
	}
	for _, want := range []string{
		"tenant entry:", "acme",
		"palette user:", "Dee Veloper <dev@acme.test>",
		"acme (tenant aaaaaaaaaaaaaaaaaaaaaaaa)",
		"none: project access only",
		"2 with access, 1 role assigned directly",
		"user dev@acme.test",
		"team-a, viewers",
		"session:", "expires ",
		"2 clusters, built ", "(3h ago)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// One blocking Palette call, and no token in the output.
	if n := calls.Load(); n != 1 {
		t.Errorf("Palette calls = %d, want 1", n)
	}
	sess, _ := (&session.Manager{File: p.SessionFile()}).Load()
	for _, secret := range []string{rt, sess.IDToken, "REFRESH-SECRET"} {
		if strings.Contains(out+e, secret) {
			t.Errorf("output holds a token")
		}
	}
}

func TestWhoamiFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		accept    bool
		dropLogin bool
		wantOut   string // "" means stdout must be empty
		wantErr   string
	}{
		{"no session", true, true, "", "not logged in to tenant entry acme: run: kubectl palette login --tenant acme"},
		{"session rejected", false, false, "user dev@acme.test", "no longer accepted by Palette"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, time.Now().Add(time.Hour))
			whoamiEntry(t, h, "rt-acme", tc.accept)
			if tc.dropLogin {
				if err := os.Remove(h.a.Paths.Root().ForTenant("acme").SessionFile()); err != nil {
					t.Fatal(err)
				}
			}
			code, out, e := h.run("whoami", "--tenant", "acme")
			if code == 0 {
				t.Fatalf("exit 0, want a failure:\n%s", out)
			}
			if !strings.Contains(e, tc.wantErr) {
				t.Errorf("stderr lacks %q:\n%s", tc.wantErr, e)
			}
			if tc.wantOut == "" && out != "" {
				t.Errorf("stdout = %q, want none", out)
			}
			if !strings.Contains(out, tc.wantOut) {
				t.Errorf("stdout lacks %q:\n%s", tc.wantOut, out)
			}
			if strings.Contains(e, "login --tenant acme") == false {
				t.Errorf("stderr does not name the login command:\n%s", e)
			}
		})
	}
}

// A token Palette rejects is renewed, as in every other command. The rows must then
// describe the renewed session, the one Palette answered, and name its login.
func TestWhoamiDescribesTheRenewedSession(t *testing.T) {
	h := newHarness(t, time.Now().Add(time.Hour))
	newExp := time.Now().Add(6 * time.Hour)
	newID := jwtClaims(fmt.Sprintf(`{"exp":%d,"email":"dev@acme.test","groups":["renewed-group"]}`, newExp.Unix()))
	var me, renew atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			renew.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"access_token":"a","token_type":"Bearer","id_token":%q,"refresh_token":"rt-new"}`, newID)
		case r.URL.Path != "/v1/users/me":
			http.NotFound(w, r)
		case r.Header.Get("Authorization") != "rt-new":
			me.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			me.Add(1)
			fmt.Fprint(w, whoamiMe)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := h.namedCfg("acme")
	cfg.APIURL, cfg.TokenURL = srv.URL, srv.URL+"/token"
	h.addEntry(t, "acme", cfg, "rt-old", "acme")
	p := h.a.Paths.Root().ForTenant("acme")
	exp := time.Now().Add(time.Hour)
	old := jwtClaims(fmt.Sprintf(`{"exp":%d,"email":"dev@acme.test","groups":["old-group"]}`, exp.Unix()))
	m := &session.Manager{File: p.SessionFile(), LockPath: p.SessionLock()}
	if err := m.Save(session.Session{IDToken: old, RefreshToken: "rt-old", IDExpiry: exp}); err != nil {
		t.Fatal(err)
	}

	code, out, e := h.run("whoami", "--tenant", "acme")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, e)
	}
	if !strings.Contains(out, "renewed-group") || strings.Contains(out, "old-group") {
		t.Errorf("rows do not describe the renewed session:\n%s", out)
	}
	if !strings.Contains(out, "Dee Veloper") {
		t.Errorf("output lacks the Palette user:\n%s", out)
	}
	if me.Load() != 2 || renew.Load() != 1 {
		t.Errorf("users/me calls = %d, renewals = %d, want 2 and 1", me.Load(), renew.Load())
	}
}
