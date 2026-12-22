package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/craig-ai-tooling/kubectl-palette/internal/config"
)

const uidHidden = "aaaabbbbccccddddeeeeffff"

// hiddenUIDServer is a tenant whose only SSO is its own IdP, so /v1/auth/org carries no
// UID. It accepts a password login and a switch from the "rt-spectro" session.
func hiddenUIDServer(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, auth := r.URL.Path, r.Header.Get("Authorization")
		switch {
		case p == "/v1/auth/org":
			fmt.Fprint(w, `{"orgName":"hidden-org","authType":"oidc","rootDomain":"127.0.0.1","redirectUrl":"https://idp.example.com/auth"}`)
		case p == "/v1/oidc/tenant/"+uidHidden+"/.well-known/jwks.json":
			fmt.Fprint(w, `{"keys":[]}`)
		case p == "/v1/oidc/tenant/"+uidHidden+"/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL + "/v1/oidc/tenant/" + uidHidden})
		case p == "/v1/auth/authenticate" && r.Method == http.MethodPost:
			var b map[string]string
			json.NewDecoder(r.Body).Decode(&b)
			if b["emailId"] != "me@example.com" || b["password"] != "s3cret-pw" || b["org"] != "hidden-org" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `{"Authorization":"pw-token"}`)
		case p == "/v1/auth/org/hidden-org/switch" && r.Method == http.MethodPost:
			if auth != "rt-spectro" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `{"Authorization":"switch-token"}`)
		case p == "/v1/users/me" && (auth == "pw-token" || auth == "switch-token" || auth == "rt-hidden-org"):
			fmt.Fprintf(w, `{"status":{"tenant":{"orgName":"hidden-org","tenantUid":%q}}}`, uidHidden)
		case auth != "rt-hidden-org":
			w.WriteHeader(401)
		case p == "/v1/dashboard/spectroclusters/metadata":
			fmt.Fprint(w, `{"items":[]}`)
		case p == "/v1/dashboard/projects":
			fmt.Fprint(w, `{"items":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLoginLooksUpHiddenUID(t *testing.T) {
	for _, tc := range []struct {
		name               string
		tty, spectro       bool
		password, wantErr  string
		wantPasswordPrompt bool
	}{
		{name: "password at the terminal", tty: true, password: "s3cret-pw", wantPasswordPrompt: true},
		{name: "switch from a saved session", spectro: true},
		{name: "wrong password", tty: true, password: "nope", wantErr: "rejected the email or password", wantPasswordPrompt: true},
		{name: "no terminal, no session", wantErr: "does not publish the tenant UID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, time.Now().Add(time.Hour))
			srv := hiddenUIDServer(t)
			h.a.Login = fakeLogin(map[string]string{uidHidden: "hidden-org"})
			h.a.StdinIsTTY, h.a.StderrIsTTY = tc.tty, tc.tty
			h.a.Stdin = strings.NewReader("me@example.com\n")
			prompted := false
			h.a.ReadPassword = func() (string, error) { prompted = true; return tc.password, nil }
			if tc.spectro {
				h.addEntry(t, "spectro", config.Config{Issuer: srv.URL + "/v1/oidc/tenant/0123456789abcdef01234567", ClientID: "0123456789abcdef01234567", APIURL: srv.URL}, "rt-spectro", "spectro")
			}
			code, _, e := h.run("login", "--server", srv.URL, "--tenant", "hidden-org", "--no-browser", "--no-contexts")
			if prompted != tc.wantPasswordPrompt {
				t.Fatalf("password prompt = %v, want %v", prompted, tc.wantPasswordPrompt)
			}
			if strings.Contains(e, "s3cret-pw") || strings.Contains(e, "pw-token") || strings.Contains(e, "switch-token") {
				t.Fatalf("secret in output:\n%s", e)
			}
			if tc.wantErr != "" {
				if code == 0 || !strings.Contains(e, tc.wantErr) {
					t.Fatalf("exit %d, want error %q:\n%s", code, tc.wantErr, e)
				}
				return
			}
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, e)
			}
			cfg, err := h.a.Paths.Root().ForTenant("hidden-org").Load()
			if err != nil || cfg.ClientID != uidHidden || cfg.Org != "hidden-org" {
				t.Fatalf("saved %+v %v", cfg, err)
			}
			if !strings.Contains(e, "--tenant "+uidHidden) {
				t.Fatalf("no next-time hint:\n%s", e)
			}
		})
	}
}
