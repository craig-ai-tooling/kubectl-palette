package oidc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/craig-ai-tooling/kubectl-palette/internal/config"
	"github.com/craig-ai-tooling/kubectl-palette/internal/session"
)

// fakeIssuer is a minimal OIDC provider: discovery, JWKS and a token endpoint.
type fakeIssuer struct {
	t        *testing.T
	srv      *httptest.Server
	key      *rsa.PrivateKey
	s256     bool
	mu       sync.Mutex
	nonce    string
	challeng string
	refresh  string // the refresh token currently valid
	n        int
	// tokenMode: "" normal, "200error" returns {"error":..} with HTTP 200, "500" fails
	tokenMode string
	gotForm   url.Values
}

func newIssuer(t *testing.T) *fakeIssuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{t: t, key: key, refresh: "rt-0"}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		d := map[string]any{
			"issuer": f.srv.URL, "authorization_endpoint": f.srv.URL + "/auth", "token_endpoint": f.srv.URL + "/token",
			"jwks_uri": f.srv.URL + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"},
		}
		if f.s256 {
			d["code_challenge_methods_supported"] = []string{"S256"}
		}
		json.NewEncoder(w).Encode(d)
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", f.token)
	return f
}

func (f *fakeIssuer) idToken(nonce string, life time.Duration) string {
	sig, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: &jose.JSONWebKey{Key: f.key, KeyID: "k"}}, (&jose.SignerOptions{}).WithType("JWT"))
	c := map[string]any{"iss": f.srv.URL, "aud": "client-1", "sub": "u", "email": "a@b.c", "exp": time.Now().Add(life).Unix(), "iat": time.Now().Unix()}
	if nonce != "" {
		c["nonce"] = nonce
	}
	s, err := jwt.Signed(sig).Claims(c).Serialize()
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fakeIssuer) token(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.ParseForm()
	f.gotForm = r.PostForm
	w.Header().Set("Content-Type", "application/json")
	switch f.tokenMode {
	case "200error":
		fmt.Fprint(w, `{"error":"session not found","error_description":"nope"}`)
		return
	case "500":
		http.Error(w, "boom", 500)
		return
	case "429":
		http.Error(w, "boom", 429)
		return
	case "busy":
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":"temporarily_unavailable"}`)
		return
	}
	user, pass, basic := r.BasicAuth()
	id, sec := r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	if basic {
		id, sec = user, pass
	}
	if id != "client-1" || sec != "secret-1" {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":"invalid_client"}`)
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		if f.s256 && r.PostForm.Get("code_verifier") == "" {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
		if r.PostForm.Get("code") != "good-code" {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
	case "refresh_token":
		if r.PostForm.Get("refresh_token") != f.refresh {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
	}
	f.n++
	f.refresh = fmt.Sprintf("rt-%d", f.n)
	n := f.nonce
	if r.PostForm.Get("grant_type") == "refresh_token" {
		n = ""
	}
	json.NewEncoder(w).Encode(map[string]any{
		"access_token": "at", "token_type": "Bearer", "refresh_token": f.refresh, "expires_in": 3600,
		"id_token": f.idToken(n, time.Hour),
	})
}

func (f *fakeIssuer) cfg() config.Config {
	return config.Config{Issuer: f.srv.URL, ClientID: "client-1", ClientSecret: "secret-1", APIURL: "http://api"}
}

// browser plays the user: it follows the auth URL's redirect with a code.
func (f *fakeIssuer) browser(code, stateOverride string) func(string) error {
	return func(authURL string) error {
		u, _ := url.Parse(authURL)
		q := u.Query()
		f.mu.Lock()
		f.nonce = q.Get("nonce")
		f.mu.Unlock()
		if q.Get("access_type") != "offline" || q.Get("scope") != "openid profile email" {
			f.t.Errorf("auth params: %v", q)
		}
		if f.s256 != (q.Get("code_challenge_method") == "S256") {
			f.t.Errorf("PKCE mismatch: s256=%v params=%v", f.s256, q)
		}
		st := q.Get("state")
		if stateOverride != "" {
			st = stateOverride
		}
		go func() {
			resp, err := http.Get(q.Get("redirect_uri") + "/?code=" + code + "&state=" + url.QueryEscape(st))
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
		return nil
	}
}

func TestLogin(t *testing.T) {
	for _, tc := range []struct {
		name, code, state string
		s256              bool
		wantErr           string
	}{
		{"no pkce", "good-code", "", false, ""},
		{"pkce when advertised", "good-code", "", true, ""},
		{"bad code", "bad-code", "", false, "exchange login code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssuer(t)
			f.s256 = tc.s256
			var out strings.Builder
			s, cfg, err := Login(context.Background(), LoginOptions{
				Cfg: f.cfg(), Out: &out, Ports: []int{0}, OpenBrowser: f.browser(tc.code, tc.state), Timeout: 10 * time.Second,
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.RefreshToken != "rt-1" || s.IDToken == "" || cfg.TokenURL != f.srv.URL+"/token" || cfg.AuthURL == "" {
				t.Fatalf("%+v %+v", s, cfg)
			}
			if exp, _ := session.Expiry(s.IDToken); !exp.Equal(s.IDExpiry) {
				t.Fatalf("expiry %v vs %v", s.IDExpiry, exp)
			}
			if !strings.Contains(out.String(), "/auth?") {
				t.Fatalf("URL not printed: %s", out.String())
			}
		})
	}
}

// A reply with another state is not this login's: a tab of an earlier attempt, or a page
// calling the port. It is refused, the terminal says so once, and the login still completes.
func TestLoginIgnoresForeignCallback(t *testing.T) {
	f := newIssuer(t)
	get := func(u string) int {
		resp, err := http.Get(u)
		if err != nil {
			t.Error(err)
			return 0
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	var mu sync.Mutex
	var out strings.Builder
	s, _, err := Login(context.Background(), LoginOptions{
		Cfg: f.cfg(), Out: &syncWriter{&mu, &out}, Ports: []int{0}, Timeout: 10 * time.Second,
		OpenBrowser: func(authURL string) error {
			u, _ := url.Parse(authURL)
			q := u.Query()
			f.mu.Lock()
			f.nonce = q.Get("nonce")
			f.mu.Unlock()
			go func() {
				r := q.Get("redirect_uri")
				for _, stray := range []string{"/?code=bad-code&state=evil", "/?error=access_denied&state=", "/?code=good-code"} {
					if c := get(r + stray); c != http.StatusBadRequest {
						t.Errorf("%s answered %d, want 400", stray, c)
					}
				}
				// Give the note time to print before the real reply ends the wait.
				time.Sleep(50 * time.Millisecond)
				get(r + "/?code=good-code&state=" + url.QueryEscape(q.Get("state")))
			}()
			return nil
		},
	})
	if err != nil || s.RefreshToken != "rt-1" {
		t.Fatalf("session %+v err %v", s, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(out.String(), "Ignored a login reply"); n != 1 {
		t.Fatalf("note printed %d times: %s", n, out.String())
	}
}

// A lone foreign reply never logs anyone in: the login times out.
func TestLoginForeignCallbackAloneTimesOut(t *testing.T) {
	f := newIssuer(t)
	_, _, err := Login(context.Background(), LoginOptions{
		Cfg: f.cfg(), Out: io.Discard, Ports: []int{0}, OpenBrowser: f.browser("good-code", "evil"), Timeout: 300 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
}

// The redirect goes to "localhost", which can mean 127.0.0.1 or ::1. Both must be ours.
func TestListenTakesBothLoopbacks(t *testing.T) {
	probe, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	defer probe.Close()
	busy := probe.Addr().(*net.TCPAddr).Port

	lns, port, err := listen([]int{0})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lns {
		defer l.Close()
	}
	if len(lns) != 2 {
		t.Fatalf("%d listeners, want 127.0.0.1 and ::1", len(lns))
	}
	for _, host := range []string{"127.0.0.1", "::1"} {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprint(port)), time.Second)
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		c.Close()
	}

	// Another program holds [::1]:<busy>: that port is skipped, though 127.0.0.1 is free.
	if _, _, err := listen([]int{busy}); err == nil || !strings.Contains(err.Error(), "no free login port") {
		t.Fatalf("a port taken on ::1 was used: err = %v", err)
	}
	again, got, err := listen([]int{busy, 0})
	if err != nil || got == busy {
		t.Fatalf("port %d err %v, want the next port", got, err)
	}
	for _, l := range again {
		l.Close()
	}
}

func TestIssuerErrorIsQuotedAndExplained(t *testing.T) {
	for _, tc := range []struct{ name, query, want string }{
		{"code only", "error=access_denied", `issuer returned error "access_denied"`},
		{"with a description", "error=access_denied&error_description=No+role", `issuer returned error "access_denied": "No role"`},
		{"control characters", "error=x%1b%5b2J", `issuer returned error "x\x1b[2J"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if got := issuerError(q).Error(); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// Codes and tokens never go to a plain http endpoint, and the keys that verify a token never
// come from one, whatever discovery says.
func TestDiscoverRefusesPlainHTTPEndpoints(t *testing.T) {
	for _, tc := range []struct{ key, want string }{
		{"authorization_endpoint", "authorization endpoint"},
		{"token_endpoint", "token endpoint"},
		{"jwks_uri", "signing keys URL"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				doc := map[string]any{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/auth",
					"token_endpoint": srv.URL + "/token", "jwks_uri": srv.URL + "/jwks"}
				doc[tc.key] = "http://palette.example.com/x"
				json.NewEncoder(w).Encode(doc)
			}))
			t.Cleanup(srv.Close)
			if _, _, err := Discover(context.Background(), srv.URL, nil); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "https") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestLoginNonceMismatch(t *testing.T) {
	f := newIssuer(t)
	br := f.browser("good-code", "")
	_, _, err := Login(context.Background(), LoginOptions{Cfg: f.cfg(), Out: io.Discard, Ports: []int{0}, Timeout: 10 * time.Second,
		OpenBrowser: func(u string) error {
			err := br(u)
			f.mu.Lock()
			f.nonce = "attacker-nonce"
			f.mu.Unlock()
			return err
		}})
	if err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoginTimeout(t *testing.T) {
	f := newIssuer(t)
	_, _, err := Login(context.Background(), LoginOptions{Cfg: f.cfg(), Out: io.Discard, Ports: []int{0}, Timeout: 50 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
}

func TestRefresh(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		rt      string
		wantErr error
		wantMsg string
	}{
		{"rotates", "", "rt-0", nil, ""},
		{"200 with error body", "200error", "rt-0", session.ErrSessionGone, "session not found"},
		{"rejected token", "", "stale", session.ErrSessionGone, "invalid_grant"},
		{"server error is transient", "500", "rt-0", nil, "HTTP 500"},
		{"rate limit is transient", "429", "rt-0", nil, "HTTP 429"},
		{"busy issuer is transient", "busy", "rt-0", nil, "temporarily_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssuer(t)
			f.tokenMode = tc.mode
			cfg := f.cfg()
			cfg.TokenURL = f.srv.URL + "/token"
			id, rt, err := Refresher{Cfg: cfg}.Refresh(context.Background(), tc.rt)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) || !strings.Contains(err.Error(), tc.wantMsg) {
					t.Fatalf("err = %v", err)
				}
			case tc.wantMsg != "":
				if err == nil || errors.Is(err, session.ErrSessionGone) || !strings.Contains(err.Error(), tc.wantMsg) {
					t.Fatalf("must stay transient and say %q, got %v", tc.wantMsg, err)
				}
				if strings.Contains(err.Error(), "boom") {
					t.Fatalf("the reply body is in the error: %v", err)
				}
			default:
				if err != nil || rt != "rt-1" || id == "" {
					t.Fatalf("id %q rt %q err %v", id, rt, err)
				}
			}
		})
	}
}

func TestRefresherNeedsTokenURL(t *testing.T) {
	if _, _, err := (Refresher{}).Refresh(context.Background(), "x"); err == nil {
		t.Fatal("expected error")
	}
}

// pasteLogin runs Login with a pipe as input. grab captures the auth URL, and the test
// then feeds lines through feed.
func pasteLogin(t *testing.T, f *fakeIssuer, script func(authURL string, redirect, state string, feed func(string)), hint string) (session.Session, string, error) {
	t.Helper()
	pr, pw := io.Pipe()
	defer pw.Close()
	var out strings.Builder
	var mu sync.Mutex
	feed := func(s string) {
		if _, err := io.WriteString(pw, s+"\n"); err != nil {
			t.Errorf("feed: %v", err)
		}
	}
	s, _, err := Login(context.Background(), LoginOptions{
		Cfg: f.cfg(), Out: &syncWriter{&mu, &out}, Ports: []int{0}, Timeout: 10 * time.Second, In: pr, Hint: hint,
		OpenBrowser: func(authURL string) error {
			u, _ := url.Parse(authURL)
			q := u.Query()
			f.mu.Lock()
			f.nonce = q.Get("nonce")
			f.mu.Unlock()
			go script(authURL, q.Get("redirect_uri"), q.Get("state"), feed)
			return nil
		},
	})
	pr.Close()
	mu.Lock()
	defer mu.Unlock()
	return s, out.String(), err
}

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func TestLoginPaste(t *testing.T) {
	for _, tc := range []struct {
		name    string
		script  func(authURL, redirect, state string, feed func(string))
		wantErr string
		wantOut string
	}{
		{"full redirected url", func(_, r, st string, feed func(string)) {
			feed(r + "/?code=good-code&state=" + url.QueryEscape(st))
		}, "", "paste it here"},
		{"query string only", func(_, _, st string, feed func(string)) {
			feed("?code=good-code&state=" + url.QueryEscape(st))
		}, "", ""},
		{"wrong state then correct", func(_, r, st string, feed func(string)) {
			feed(r + "/?code=good-code&state=evil")
			feed(r + "/?code=good-code&state=" + url.QueryEscape(st))
		}, "", "different login attempt"},
		{"garbage then callback", func(_, r, st string, feed func(string)) {
			feed("hello there")
			feed("")
			resp, err := http.Get(r + "/?code=good-code&state=" + url.QueryEscape(st))
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}, "", "did not look like"},
		{"access denied paste", func(_, r, st string, feed func(string)) {
			feed(r + "/?error=access_denied&state=" + url.QueryEscape(st))
		}, "access_denied", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssuer(t)
			s, out, err := pasteLogin(t, f, tc.script, "ssh -L 8000:localhost:8000 jump")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.RefreshToken != "rt-1" || s.IDToken == "" {
				t.Fatalf("%+v", s)
			}
			if !strings.Contains(out, "ssh -L 8000") || !strings.Contains(out, tc.wantOut) {
				t.Fatalf("output missing text %q: %s", tc.wantOut, out)
			}
		})
	}
}

func TestLoginNoPasteHintsWhenInNil(t *testing.T) {
	f := newIssuer(t)
	var out strings.Builder
	_, _, err := Login(context.Background(), LoginOptions{Cfg: f.cfg(), Out: &out, Ports: []int{0}, Timeout: 50 * time.Millisecond})
	if err == nil {
		t.Fatal("expected timeout")
	}
	if strings.Contains(out.String(), "paste it here") {
		t.Fatalf("paste instructions printed without In: %s", out.String())
	}
}

func TestHeadless(t *testing.T) {
	for _, tc := range []struct {
		name string
		goos string
		env  map[string]string
		want bool
	}{
		{"linux desktop X11", "linux", map[string]string{"DISPLAY": ":0"}, false},
		{"linux desktop wayland", "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, false},
		{"linux no display", "linux", nil, true},
		{"linux display over ssh", "linux", map[string]string{"DISPLAY": "localhost:10", "SSH_CONNECTION": "a b c d"}, true},
		{"linux ssh tty", "linux", map[string]string{"DISPLAY": ":0", "SSH_TTY": "/dev/pts/1"}, true},
		{"darwin local", "darwin", nil, false},
		{"darwin ssh", "darwin", map[string]string{"SSH_CONNECTION": "x"}, true},
		{"windows local", "windows", nil, false},
		{"windows ssh tty", "windows", map[string]string{"SSH_TTY": "x"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Headless(tc.goos, func(k string) string { return tc.env[k] }); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A 307 makes the client send the request body again. A refresh token must not go out over
// plain http because the token endpoint answered with one, and the session is not over.
func TestRefreshRefusesRedirectToHTTP(t *testing.T) {
	var asked []string
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.Scheme+"://"+r.URL.Host)
		return &http.Response{StatusCode: http.StatusTemporaryRedirect, Request: r, Body: http.NoBody,
			Header: http.Header{"Location": {"http://idp.example/token"}}}, nil
	})}
	r := Refresher{Cfg: config.Config{ClientID: "c", TokenURL: "https://idp.example/token"}, HTTP: hc}
	_, _, err := r.Refresh(context.Background(), "rt-0")
	if err == nil || !strings.Contains(err.Error(), "must use https") || errors.Is(err, session.ErrSessionGone) {
		t.Fatalf("err %v", err)
	}
	// The oauth2 library may ask twice, with the client id in the header and in the body.
	for _, u := range asked {
		if u != "https://idp.example" {
			t.Fatalf("requests went to %v", asked)
		}
	}
}

func TestAddrInUseOn(t *testing.T) {
	for _, tc := range []struct {
		name string
		goos string
		err  error
		want bool
	}{
		{"in use", "linux", syscall.EADDRINUSE, true},
		{"no IPv6", "linux", syscall.EADDRNOTAVAIL, false},
		{"Windows in use", "windows", syscall.Errno(10048), true},
		{"Windows, held by one program alone", "windows", syscall.Errno(10013), true},
		{"Windows no IPv6", "windows", syscall.Errno(10049), false},
		{"other error", "windows", errors.New("x"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := addrInUseOn(tc.goos, fmt.Errorf("listen: %w", tc.err)); got != tc.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}
