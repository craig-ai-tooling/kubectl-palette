package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The older login forms take an issuer and an API URL as they are given. Neither may be plain
// http: the login code and the session token go there.
func TestLoginRefusesPlainHTTP(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"issuer", []string{"--issuer", "http://palette.example.com/v1/oidc/tenant/x", "--client-id", "x", "--api-url", "https://palette.example.com"}, "issuer"},
		{"api url", []string{"--issuer", "https://palette.example.com/v1/oidc/tenant/x", "--client-id", "x", "--api-url", "http://palette.example.com"}, "API URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, time.Now().Add(time.Hour))
			opened := false
			h.a.Login = nil
			h.a.OpenBrowser = func(string) error { opened = true; return nil }
			code, _, e := h.run(append([]string{"login", "--no-browser"}, tc.args...)...)
			if code == 0 || !strings.Contains(e, tc.want) || !strings.Contains(e, "must use https") || opened {
				t.Fatalf("code %d opened %v: %s", code, opened, e)
			}
		})
	}
}

// A certificate the system does not trust is the first thing a self-hosted Palette with a
// private CA runs into, so the error says which flag helps.
func TestLoginUntrustedCertificateNamesCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	h := newHarness(t, time.Now().Add(time.Hour))
	code, _, e := h.run("login", "--server", srv.URL, "--tenant", "acme")
	if code == 0 || !strings.Contains(e, "--ca-file") {
		t.Fatalf("code %d: %s", code, e)
	}
	// Any other failure gets no such hint.
	if err := caHint(context.Canceled, ""); strings.Contains(err.Error(), "--ca-file") {
		t.Fatalf("hint on an unrelated error: %v", err)
	}
}
