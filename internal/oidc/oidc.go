// Package oidc runs the browser login against the Palette tenant issuer and refreshes
// sessions with the refresh token.
package oidc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"syscall"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/craig-ai-tooling/kubectl-palette/internal/config"
	"github.com/craig-ai-tooling/kubectl-palette/internal/palette"
	"github.com/craig-ai-tooling/kubectl-palette/internal/session"
)

// DefaultPorts are the loopback ports the Palette auth endpoint accepted in testing.
var DefaultPorts = []int{8000, 18000}

// Scopes requested at login. The ID token carries groups without any extra scope.
var Scopes = []string{gooidc.ScopeOpenID, "profile", "email"}

// errorBodyTransport turns Palette's "HTTP 200 with an error JSON body" token replies
// into HTTP 400, so the oauth2 library reports them as errors with the server's message.
type errorBodyTransport struct{ base http.RoundTripper }

func (t errorBodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if rerr != nil {
		return nil, rerr
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	var probe struct {
		Error       string `json:"error"`
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
	}
	if json.Unmarshal(body, &probe) == nil && probe.Error != "" && probe.AccessToken == "" && probe.IDToken == "" {
		resp.StatusCode = http.StatusBadRequest
		resp.Status = "400 Bad Request"
	}
	return resp, nil
}

// WrapHTTP returns a client that applies the 200-with-error rule on top of hc, and follows no
// redirect to plain http unless hc has a redirect policy of its own.
func WrapHTTP(hc *http.Client) *http.Client {
	if hc == nil {
		hc = palette.NewHTTPClient()
	}
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c := *hc
	c.Transport = errorBodyTransport{base: base}
	if c.CheckRedirect == nil {
		c.CheckRedirect = palette.HTTPSRedirects
	}
	return &c
}

// Endpoints are what discovery tells us.
type Endpoints struct {
	AuthURL  string
	TokenURL string
	S256     bool // the issuer advertises PKCE S256
}

// Discover reads the issuer's discovery document.
func Discover(ctx context.Context, issuer string, hc *http.Client) (*gooidc.Provider, Endpoints, error) {
	ctx = gooidc.ClientContext(ctx, WrapHTTP(hc))
	p, err := gooidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, Endpoints{}, fmt.Errorf("discover %s: %w", issuer, err)
	}
	var claims struct {
		Methods []string `json:"code_challenge_methods_supported"`
		JWKS    string   `json:"jwks_uri"`
	}
	_ = p.Claims(&claims)
	ep := p.Endpoint()
	e := Endpoints{AuthURL: ep.AuthURL, TokenURL: ep.TokenURL}
	// The login code, the client secret and every refresh token go to the first two. The keys
	// that prove who an ID token is from come from the third.
	for _, u := range []struct{ what, url string }{
		{"authorization endpoint", e.AuthURL}, {"token endpoint", e.TokenURL}, {"signing keys URL", claims.JWKS},
	} {
		if err := palette.CheckHTTPS(u.what, u.url); err != nil {
			return nil, Endpoints{}, fmt.Errorf("discover %s: %w", issuer, err)
		}
	}
	for _, m := range claims.Methods {
		if m == "S256" {
			e.S256 = true
		}
	}
	return p, e, nil
}

func oauthConfig(c config.Config, redirect string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		Endpoint:     oauth2.Endpoint{AuthURL: c.AuthURL, TokenURL: c.TokenURL},
		RedirectURL:  redirect,
		Scopes:       Scopes,
	}
}

// Refresher refreshes sessions at the saved token endpoint without discovery.
type Refresher struct {
	Cfg  config.Config
	HTTP *http.Client
}

// Refresh implements session.Refresher.
func (r Refresher) Refresh(ctx context.Context, refreshToken string) (string, string, error) {
	if r.Cfg.TokenURL == "" {
		return "", "", errors.New("no token endpoint saved: run: kubectl palette login")
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, WrapHTTP(r.HTTP))
	oc := oauthConfig(r.Cfg, "")
	tok, err := oc.TokenSource(ctx, &oauth2.Token{RefreshToken: refreshToken, Expiry: time.Now().Add(-time.Hour)}).Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && re.Response != nil && !transient(re) {
			if re.ErrorCode != "" {
				return "", "", fmt.Errorf("%w (issuer said %q)", session.ErrSessionGone, re.ErrorCode)
			}
			return "", "", session.ErrSessionGone
		}
		return "", "", tokenError(err)
	}
	id, _ := tok.Extra("id_token").(string)
	if id == "" {
		return "", "", errors.New("refresh reply had no id_token")
	}
	return id, tok.RefreshToken, nil
}

// transient reports whether the issuer refused a refresh for a reason that says nothing about
// the refresh token: it is down, busy or limiting requests. The session is kept and the next
// call tries again, instead of a new browser login.
func transient(re *oauth2.RetrieveError) bool {
	switch re.ErrorCode {
	case "temporarily_unavailable", "server_error", "slow_down":
		return true
	}
	switch c := re.Response.StatusCode; c {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	default:
		return c >= 500
	}
}

// tokenError replaces the oauth2 library's error for a reply it could not read as OAuth. That
// one quotes the whole body, which can be a proxy's HTML page and is never to be printed.
func tokenError(err error) error {
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) || re.Response == nil || re.ErrorCode != "" {
		return err
	}
	return fmt.Errorf("the token endpoint answered HTTP %d", re.Response.StatusCode)
}

// LoginOptions drive the browser flow.
type LoginOptions struct {
	Cfg         config.Config
	HTTP        *http.Client
	Ports       []int
	Out         io.Writer
	OpenBrowser func(url string) error // nil prints only
	Timeout     time.Duration
	// In, when set, lets the user paste the redirected address back into the terminal.
	// Nil disables the paste path.
	In io.Reader
	// Hint is extra text printed after the URL, such as an ssh port-forward command.
	Hint string
}

// Headless reports whether a browser is unlikely to be available on this machine. The
// caller uses it to skip opening one. goos is runtime.GOOS and getenv is os.Getenv.
func Headless(goos string, getenv func(string) string) bool {
	if getenv("SSH_CONNECTION") != "" || getenv("SSH_TTY") != "" {
		return true
	}
	switch goos {
	case "darwin", "windows":
		return false
	}
	return getenv("DISPLAY") == "" && getenv("WAYLAND_DISPLAY") == ""
}

// parsePasted reads a pasted line as a full redirect URL or a bare query string.
func parsePasted(line string) (url.Values, bool) {
	line = strings.Trim(strings.TrimSpace(line), "\"'<>")
	if line == "" {
		return nil, false
	}
	raw := line
	if strings.Contains(line, "://") {
		u, err := url.Parse(line)
		if err != nil {
			return nil, false
		}
		raw = u.RawQuery
	} else if i := strings.Index(line, "?"); i >= 0 {
		raw = line[i+1:]
	}
	q, err := url.ParseQuery(raw)
	if err != nil || (q.Get("code") == "" && q.Get("error") == "") {
		return nil, false
	}
	return q, true
}

func randomString() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// listen opens the first port that is free on both loopback addresses. The redirect goes to
// "localhost", which a browser may try as ::1 first. With only 127.0.0.1 open, another
// program on [::1]:<port> (a dev server, another user of this machine) would receive the
// login code instead. A machine without IPv6 gets the 127.0.0.1 listener alone.
func listen(ports []int) ([]net.Listener, int, error) {
	if len(ports) == 0 {
		ports = DefaultPorts
	}
	var last error
	for _, p := range ports {
		l4, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			last = err
			continue
		}
		port := l4.Addr().(*net.TCPAddr).Port // port 0 asks the OS, used by tests
		l6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
		switch {
		case err == nil:
			return []net.Listener{l4, l6}, port, nil
		case !addrInUse(err):
			return []net.Listener{l4}, port, nil
		}
		l4.Close()
		last = err
	}
	return nil, 0, fmt.Errorf("no free login port among %v, close the program that uses one and try again: %w", ports, last)
}

// addrInUse reports whether a listen failed because another program has the address.
func addrInUse(err error) bool { return addrInUseOn(runtime.GOOS, err) }

func addrInUseOn(goos string, err error) bool {
	// Windows does not report either as a syscall.E constant. It answers "access denied", not
	// "in use", when the other program opened the port for itself alone.
	const wsaEACCES, wsaEADDRINUSE = 10013, 10048
	var no syscall.Errno
	if !errors.As(err, &no) {
		return false
	}
	return no == syscall.EADDRINUSE || goos == "windows" && (no == wsaEADDRINUSE || no == wsaEACCES)
}

// issuerError is the error a redirect carries, with the issuer's explanation when it sent
// one. Both come from a URL, so they are quoted before they reach the terminal.
func issuerError(q url.Values) error {
	msg := fmt.Sprintf("issuer returned error %q", q.Get("error"))
	if d := []rune(q.Get("error_description")); len(d) > 0 {
		msg += fmt.Sprintf(": %q", string(d[:min(len(d), 300)]))
	}
	return errors.New(msg)
}

// Login runs the authorization-code flow and returns the new session and the config with
// the discovered endpoints filled in.
func Login(ctx context.Context, o LoginOptions) (session.Session, config.Config, error) {
	cfg := o.Cfg
	hc := WrapHTTP(o.HTTP)
	prov, ep, err := Discover(ctx, cfg.Issuer, o.HTTP)
	if err != nil {
		return session.Session{}, cfg, err
	}
	cfg.AuthURL, cfg.TokenURL = ep.AuthURL, ep.TokenURL

	lns, port, err := listen(o.Ports)
	if err != nil {
		return session.Session{}, cfg, err
	}
	for _, ln := range lns {
		defer ln.Close()
	}
	redirect := fmt.Sprintf("http://localhost:%d", port)
	oc := oauthConfig(cfg, redirect)

	state, err := randomString()
	if err != nil {
		return session.Session{}, cfg, err
	}
	nonce, err := randomString()
	if err != nil {
		return session.Session{}, cfg, err
	}
	opts := []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("access_type", "offline"), gooidc.Nonce(nonce)}
	var exchange []oauth2.AuthCodeOption
	if ep.S256 {
		v := oauth2.GenerateVerifier()
		opts = append(opts, oauth2.S256ChallengeOption(v))
		exchange = append(exchange, oauth2.VerifierOption(v))
	}
	authURL := oc.AuthCodeURL(state, opts...)

	type result struct {
		code string
		err  error
	}
	resCh := make(chan result, 1)
	stray := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") == "" && q.Get("code") == "" && q.Get("error") == "" {
			http.NotFound(w, r) // favicon and probes
			return
		}
		fail := func(err error) {
			http.Error(w, "Login failed. You can close this tab.", http.StatusBadRequest)
			select {
			case resCh <- result{err: err}:
			default:
			}
		}
		if q.Get("state") != state {
			// Not the reply to this login: a tab of an earlier attempt, or another page
			// calling this port. Refuse it and keep waiting for the real one.
			http.Error(w, "This reply belongs to a different login attempt. Use the tab the plugin opened last.", http.StatusBadRequest)
			note := "Ignored a login reply from a different attempt (state does not match). Still waiting: finish the login in the tab opened last."
			if q.Get("error") != "" {
				note += " That reply said: " + issuerError(q).Error() + "."
			}
			select {
			case stray <- note:
			default:
			}
			return
		}
		if q.Get("error") != "" {
			fail(issuerError(q))
			return
		}
		if q.Get("code") == "" {
			fail(errors.New("login reply had no code"))
			return
		}
		// The code is still to be exchanged, so do not claim success here.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><body>Palette login received. Go back to the terminal. You can close this tab.</body></html>")
		select {
		case resCh <- result{code: q.Get("code")}:
		default:
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	for _, ln := range lns {
		go func() { _ = srv.Serve(ln) }()
	}
	defer srv.Close()

	fmt.Fprintf(o.Out, "Open this URL to log in:\n%s\n", authURL)
	if o.Hint != "" {
		fmt.Fprintf(o.Out, "%s\n", o.Hint)
	}
	if o.In != nil {
		fmt.Fprint(o.Out, "No browser on this machine? Open the URL in a browser on any machine.\n"+
			"After you log in, the browser goes to a localhost address that may fail to load.\n"+
			"Copy that full address from the address bar, paste it here and press Enter.\n")
	}
	if o.OpenBrowser != nil {
		if err := o.OpenBrowser(authURL); err != nil {
			fmt.Fprintf(o.Out, "Could not open a browser (%v). Open the URL yourself.\n", err)
		}
	}

	timeout := o.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	var lines chan string
	done := make(chan struct{})
	defer close(done)
	if o.In != nil {
		lines = make(chan string)
		go func() {
			sc := bufio.NewScanner(o.In)
			sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
			for {
				select {
				case <-done:
					return
				default:
				}
				if !sc.Scan() {
					return
				}
				select {
				case lines <- sc.Text():
				case <-done:
					return
				}
			}
		}()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var res result
	strayNoted := false
wait:
	for {
		select {
		case res = <-resCh:
			break wait
		case note := <-stray:
			if !strayNoted {
				strayNoted = true
				fmt.Fprintln(o.Out, note)
			}
		case line := <-lines:
			q, ok := parsePasted(line)
			switch {
			case !ok:
				fmt.Fprintln(o.Out, "That did not look like the login address. Paste the full address from the browser, it contains code= and state=.")
			case q.Get("state") != state:
				fmt.Fprintln(o.Out, "That address is from a different login attempt (state does not match). Paste the one from the URL you just opened.")
			case q.Get("error") != "":
				res = result{err: issuerError(q)}
				break wait
			case q.Get("code") == "":
				fmt.Fprintln(o.Out, "That address had no code. Paste the full address from the browser.")
			default:
				res = result{code: q.Get("code")}
				break wait
			}
		case <-timer.C:
			return session.Session{}, cfg, errors.New("login timed out waiting for the browser")
		case <-ctx.Done():
			return session.Session{}, cfg, ctx.Err()
		}
	}
	if res.err != nil {
		return session.Session{}, cfg, res.err
	}

	xctx := context.WithValue(ctx, oauth2.HTTPClient, hc)
	tok, err := oc.Exchange(xctx, res.code, exchange...)
	if err != nil {
		return session.Session{}, cfg, fmt.Errorf("exchange login code: %w", tokenError(err))
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return session.Session{}, cfg, errors.New("login reply had no id_token")
	}
	vctx := gooidc.ClientContext(ctx, hc)
	idt, err := prov.Verifier(&gooidc.Config{ClientID: cfg.ClientID}).Verify(vctx, raw)
	if err != nil {
		return session.Session{}, cfg, fmt.Errorf("verify id_token: %w", err)
	}
	if idt.Nonce != nonce {
		return session.Session{}, cfg, errors.New("id_token nonce does not match the login request")
	}
	if tok.RefreshToken == "" {
		return session.Session{}, cfg, errors.New("issuer returned no refresh token, so the session could not be renewed")
	}
	return session.Session{IDToken: raw, RefreshToken: tok.RefreshToken, IDExpiry: idt.Expiry.UTC()}, cfg, nil
}
