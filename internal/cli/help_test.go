package cli

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

var singleDash = regexp.MustCompile(`(?m)^\s+-[a-z]`)

// Every subcommand's --help spells flags with two dashes and exits 0.
func TestHelpDoubleDash(t *testing.T) {
	for _, args := range [][]string{
		{"login"}, {"token"}, {"sync"}, {"use"}, {"exec"}, {"logout"}, {"tenants"}, {"tenant"},
		{"contexts", "list"}, {"contexts", "add"}, {"contexts", "remove"}, {"contexts", "prune"},
		{"completion", "install"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			h := newHarness(t, time.Now().Add(time.Hour))
			code, _, e := h.run(append(args, "--help")...)
			if code != 0 {
				t.Fatalf("exit %d, stderr:\n%s", code, e)
			}
			if !(strings.Contains(e, "  --") || strings.Contains(e, "flags: none")) || singleDash.MatchString(e) {
				t.Fatalf("want --flag spelling, got:\n%s", e)
			}
		})
	}
}

// Hidden flags stay hidden, and login --help says where a login without --server goes.
func TestLoginHelpServer(t *testing.T) {
	h := newHarness(t, time.Now().Add(time.Hour))
	_, _, e := h.run("login", "--help")
	if strings.Contains(e, "bootstrap-json") || strings.Contains(e, "import-kubelogin-cache") {
		t.Fatalf("hidden flag shown:\n%s", e)
	}
	if !strings.Contains(e, "without it: saved tenant") {
		t.Fatalf("no server fallback in help:\n%s", e)
	}

	empty := newHarness(t, time.Now().Add(time.Hour))
	empty.a.Paths = testPaths(t.TempDir())
	empty.env["KUBECTL_PALETTE_SERVER"] = "https://palette.example.com"
	if _, _, e := empty.run("login", "--help"); !strings.Contains(e, "currently https://palette.example.com") {
		t.Fatalf("env fallback missing:\n%s", e)
	}
	delete(empty.env, "KUBECTL_PALETTE_SERVER")
	if _, _, e := empty.run("login", "--help"); !strings.Contains(e, "currently unset") {
		t.Fatalf("unset fallback missing:\n%s", e)
	}
}
