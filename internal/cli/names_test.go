package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/craig-ai-tooling/kubectl-palette/internal/shell"
)

// A name that a shell would act on is left out of plain completion, where a script may insert
// it unquoted, and stays in the PowerShell one, which quotes it. `use` still takes it, and the
// line the hook evals is quoted.
func TestNamesAShellWouldRun(t *testing.T) {
	h := newHarness(t, time.Now().Add(time.Hour))
	h.f.clusters = `[{"name":"$(id)","uid":"ua","annotations":{"projectUid":"p1"}},{"name":"web","uid":"ub","annotations":{"projectUid":"p1"}}]`
	if code, _, e := h.run("sync"); code != 0 {
		t.Fatal(e)
	}
	if _, out, _ := h.run("__complete", "use", ""); out != "web\n:4\n" {
		t.Fatalf("plain completion offered %q", out)
	}
	h.env[EnvCompWords] = "\x1fuse\x1f"
	if _, out, _ := h.run("__complete_env"); !strings.Contains(out, "$(id)\n") {
		t.Fatalf("PowerShell completion lost the name: %q", out)
	}
	code, out, e := h.run("use", "$(id)", "--print-env", "--no-context")
	path := filepath.Join(h.a.Paths.KubeDir, "Default", "$(id).yaml")
	if code != 0 || strings.TrimSpace(out) != "export KUBECONFIG="+shell.Quote(path) {
		t.Fatalf("exit %d out %q: %s", code, out, e)
	}
}

// exec takes a unique prefix. It says so, because with the meant cluster gone the prefix fits
// another one.
func TestExecNamesTheClusterAPrefixPicked(t *testing.T) {
	h := newHarness(t, time.Now().Add(time.Hour))
	for _, tc := range []struct {
		name string
		note bool
	}{{"alph", true}, {"Default/alph", true}, {"alpha", false}, {"Default/alpha", false}} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, e := h.run("exec", tc.name, "--", "get", "pods")
			if code != 7 {
				t.Fatalf("exit %d: %s", code, e)
			}
			if got := strings.Contains(e, "using Default/alpha"); got != tc.note {
				t.Fatalf("note %v, want %v: %s", got, tc.note, e)
			}
		})
	}
}

// An OIDC kubeconfig with no issuer in it says nothing about which login the cluster trusts,
// so it is not pointed at this one.
func TestKubeconfigWithoutIssuerIsRefused(t *testing.T) {
	h := newHarness(t, time.Now().Add(time.Hour))
	if code, _, e := h.run("sync"); code != 0 {
		t.Fatal(e)
	}
	next := h.f.srv.Config.Handler
	h.f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/assets/kubeconfigclient") {
			w.Write([]byte(strings.Replace(oidcKubeconfig, "--oidc-issuer-url=https://i, ", "", 1)))
			return
		}
		next.ServeHTTP(w, r)
	})
	code, _, e := h.run("use", "alpha", "--print-env")
	if code == 0 || !strings.Contains(e, "oidc-issuer-url") {
		t.Fatalf("exit %d: %s", code, e)
	}
	if _, err := os.Stat(filepath.Join(h.a.Paths.KubeDir, "Default", "alpha.yaml")); err == nil {
		t.Fatal("the kubeconfig was saved")
	}
}

// The second OIDC user of a kubeconfig is rewritten to this login's token like the first, so
// its issuer counts too.
func TestKubeconfigWithASecondIssuerIsRefused(t *testing.T) {
	h := newHarness(t, time.Now().Add(time.Hour))
	if code, _, e := h.run("sync"); code != 0 {
		t.Fatal(e)
	}
	next := h.f.srv.Config.Handler
	h.f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/assets/kubeconfigclient") {
			w.Write([]byte(oidcKubeconfig + `- name: second
  user:
    exec:
      command: kubectl
      args: [oidc-login, get-token, --oidc-issuer-url=https://idp.example, --oidc-client-id=c]
`))
			return
		}
		next.ServeHTTP(w, r)
	})
	code, _, e := h.run("use", "alpha", "--print-env")
	if code == 0 || !strings.Contains(e, "different identity provider") {
		t.Fatalf("exit %d: %s", code, e)
	}
	if _, err := os.Stat(filepath.Join(h.a.Paths.KubeDir, "Default", "alpha.yaml")); err == nil {
		t.Fatal("the kubeconfig was saved")
	}
}
