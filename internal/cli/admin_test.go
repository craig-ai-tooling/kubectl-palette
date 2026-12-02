package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/craig-ai-tooling/kubectl-palette/internal/config"
	"github.com/craig-ai-tooling/kubectl-palette/internal/kubectx"
)

const adminCert, adminKey = "CERT-PEM", "KEY-PEM"

func adminKubeconfigFor(server string, ca, cert, key []byte) string {
	b := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("apiVersion: v1\nkind: Config\ncurrent-context: kubernetes-admin@x\nclusters:\n- name: x\n  cluster: {server: %q, certificate-authority-data: %s}\ncontexts:\n- name: kubernetes-admin@x\n  context: {cluster: x, user: u}\nusers:\n- name: u\n  user: {client-certificate-data: %s, client-key-data: %s}\n",
		server, b(ca), b(cert), b(key))
}

func adminHarness(t *testing.T) (*harness, string) {
	h := ctxHarness(t)
	h.f.admin = adminKubeconfigFor("https://x.example.com", []byte("CA"), []byte(adminCert), []byte(adminKey))
	return h, h.a.Paths.AdminContextFile()
}

func adminNames(t *testing.T, file string) string {
	t.Helper()
	cs, err := kubectx.ListAdmin(file)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, c := range cs {
		n = append(n, c.Context)
	}
	return strings.Join(n, ",")
}

func credArgs(uid string) []string {
	return []string{"admin-credential", "--tenant", "default", "--issuer-id", config.IssuerID("https://i"), "--project", "Default", "--cluster", "alpha", "--uid", uid}
}

func TestUseAdminAddsContextWithNoCredential(t *testing.T) {
	h, file := adminHarness(t)
	h.mustRun(t, "use", "alpha", "--print-env")
	kc := exportValue(t, h.mustRunOut(t, "use", "alpha", "--admin", "--print-env"))
	parts := filepath.SplitList(kc)
	if len(parts) != 3 || h.a.terminalPin(kc) == "" || parts[1] != ctxFileOf(t, h) || parts[2] != file {
		t.Fatalf("KUBECONFIG = %q", kc)
	}
	if got := h.targetOf(t, kc); got != "alpha-admin" {
		t.Fatalf("current context %q", got)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode())
	}
	enc := base64.StdEncoding.EncodeToString
	for _, bad := range []string{"client-certificate", "client-key", adminKey, enc([]byte(adminKey)), enc([]byte(adminCert))} {
		if strings.Contains(string(b), bad) {
			t.Errorf("admin context file contains %q", bad)
		}
	}
	shared, _ := os.ReadFile(ctxFileOf(t, h))
	if strings.Contains(string(shared), "admin") {
		t.Fatalf("shared kubeconfig mentions admin:\n%s", shared)
	}
	h.env["KUBECONFIG"] = kc
	if out := h.mustRunOut(t, "current"); out != "Default/alpha (admin, context alpha-admin)\n" {
		t.Fatalf("current = %q", out)
	}
	if out := h.mustRunOut(t, "contexts"); !strings.Contains(out, "alpha-admin") {
		t.Fatal(out)
	}
	// A later use of another kind keeps the admin file listed, and --unset does too.
	if kc := exportValue(t, h.mustRunOut(t, "use", "beta", "--print-env")); !strings.Contains(kc, file) {
		t.Fatalf("KUBECONFIG = %q", kc)
	}
	if out := h.mustRunOut(t, "use", "--unset", "--print-env"); !strings.Contains(out, ctxFileOf(t, h)+":"+file) {
		t.Fatalf("--unset printed %q", out)
	}
	if out := h.mustRunOut(t, "shell-init", "bash"); !strings.Contains(out, file) {
		t.Fatal("shell-init does not list the admin file")
	}
	// Using it again keeps the name.
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	if got := adminNames(t, file); got != "alpha-admin" {
		t.Fatal(got)
	}
}

func TestAdminContextOptOut(t *testing.T) {
	h, file := adminHarness(t)
	h.mustRun(t, "use", "alpha", "--admin", "--no-context", "--print-env")
	h.env[config.EnvNoContexts] = "1"
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	if _, err := os.Stat(file); err == nil {
		t.Fatal("admin context added against the opt-out")
	}
}

func TestAdminContextNameNeverShadows(t *testing.T) {
	h, file := adminHarness(t)
	body := "apiVersion: v1\nkind: Config\ncontexts:\n- name: alpha-admin\n  context: {cluster: mine, user: mine}\n"
	if err := os.WriteFile(ctxFileOf(t, h), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	if got := adminNames(t, file); got != "Default/alpha-admin" {
		t.Fatal(got)
	}
}

func TestAdminCredential(t *testing.T) {
	for _, tc := range []struct {
		name    string
		before  func(*testing.T, *harness)
		uid     string
		wantErr string
		gone    bool
	}{
		{name: "ok", uid: "ua"},
		{name: "permission lost", uid: "ua", gone: true, wantErr: "do not hold", before: func(t *testing.T, h *harness) {
			h.setClusters(`[{"name":"alpha","uid":"ua","annotations":{"projectUid":"p1","permissions":"cluster.get"}}]`)
			h.mustRun(t, "sync")
		}},
		{name: "cluster rebuilt", uid: "ua", gone: true, wantErr: "cluster is gone", before: func(t *testing.T, h *harness) {
			h.setClusters(`[{"name":"alpha","uid":"new","annotations":{"projectUid":"p1","permissions":"cluster.adminKubeconfigDownload"}}]`)
			h.mustRun(t, "sync")
		}},
		{name: "another cluster without the permission", uid: "ub", wantErr: "do not hold"},
		{name: "not cached", uid: "un", wantErr: "no cached admin kubeconfig"},
		{name: "another login", uid: "ua", wantErr: "different Palette login", before: func(t *testing.T, h *harness) {
			if err := h.a.Paths.Save(config.Config{Issuer: "https://other", ClientID: "T", APIURL: h.f.srv.URL}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "logged out", uid: "ua", gone: true, wantErr: "index", before: func(t *testing.T, h *harness) {
			h.mustRun(t, "logout", "--keep-contexts")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := adminHarness(t)
			h.mustRun(t, "use", "alpha", "--admin", "--print-env")
			if tc.before != nil {
				tc.before(t, h)
			}
			n := h.f.total()
			code, out, errs := h.run(credArgs(tc.uid)...)
			if h.f.total() != n {
				t.Fatal("admin-credential made an API call")
			}
			if strings.Contains(errs, adminKey) {
				t.Fatal("key on stderr")
			}
			p, _ := h.a.Paths.ClusterFile("Default", "alpha", true)
			if _, err := os.Stat(p); (err != nil) != tc.gone {
				t.Fatalf("cached file gone = %v, want %v", err != nil, tc.gone)
			}
			if tc.wantErr != "" {
				if code == 0 || out != "" || !strings.Contains(errs, tc.wantErr) {
					t.Fatalf("%d %q %s", code, out, errs)
				}
				return
			}
			var c adminExecCredential
			if err := json.Unmarshal([]byte(out), &c); err != nil || c.Status.Cert != adminCert || c.Status.Key != adminKey {
				t.Fatalf("%v %s %s", err, out, errs)
			}
		})
	}
}

func TestAdminContextsRemoved(t *testing.T) {
	for _, args := range [][]string{
		{"logout"}, {"logout", "--keep-contexts"}, {"logout", "--all"},
		{"contexts", "remove", "alpha-admin"}, {"contexts", "remove", "--all"}, {"contexts", "remove", "--all", "--all-tenants"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			h, file := adminHarness(t)
			h.mustRun(t, "use", "alpha", "--admin", "--print-env")
			h.mustRun(t, args...)
			if got := adminNames(t, file); got != "" {
				t.Fatal(got)
			}
			p, _ := h.a.Paths.ClusterFile("Default", "alpha", true)
			if _, err := os.Stat(p); err == nil {
				t.Fatal("cached admin kubeconfig survived")
			}
		})
	}
}

func TestAdminPruneDropsGoneClusters(t *testing.T) {
	h, file := adminHarness(t)
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	h.mustRun(t, "use", "plain", "--admin", "--print-env")
	h.setClusters(`[{"name":"plain","uid":"un","annotations":{"projectUid":"p2","permissions":"cluster.adminKubeconfigDownload"}}]`)
	h.mustRun(t, "contexts", "prune")
	if got := adminNames(t, file); got != "plain-admin" {
		t.Fatal(got)
	}
}

// A user's own entries in the admin file are never removed.
func TestRemoveAdminLeavesForeignEntries(t *testing.T) {
	h, file := adminHarness(t)
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	b, _ := os.ReadFile(file)
	s := strings.Replace(string(b), "contexts:\n", "contexts:\n- name: mine\n  context: {cluster: c, user: u}\n", 1)
	if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	h.mustRun(t, "logout")
	b, _ = os.ReadFile(file)
	if !strings.Contains(string(b), "mine") || strings.Contains(string(b), "alpha-admin") {
		t.Fatalf("%s", b)
	}
}

// Normal contexts must not take an admin name: the context file is listed first, so an open
// admin terminal would move to the other cluster.
func TestNormalContextNeverTakesAdminName(t *testing.T) {
	h, _ := adminHarness(t)
	h.setClusters(`[{"name":"alpha","uid":"ua","annotations":{"projectUid":"p1","permissions":"cluster.adminKubeconfigDownload"}},
	 {"name":"alpha-admin","uid":"ux","annotations":{"projectUid":"p1","permissions":"cluster.get"}}]`)
	h.mustRun(t, "sync")
	kc := exportValue(t, h.mustRunOut(t, "use", "alpha", "--admin", "--print-env"))
	h.mustRun(t, "use", "alpha-admin", "--print-env")
	h.env["KUBECONFIG"] = kc
	if out := h.mustRunOut(t, "current"); out != "Default/alpha (admin, context alpha-admin)\n" {
		t.Fatalf("admin terminal moved: %q", out)
	}
	if got := strings.Join(h.contextNames(t), ","); got != "Default/alpha-admin" {
		t.Fatal(got)
	}
}

func TestAdminFileLifecycle(t *testing.T) {
	h, file := adminHarness(t)
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	if _, err := os.Stat(ctxFileOf(t, h)); err != nil {
		t.Fatal("no context file for kubectl to save to")
	}
	if _, err := os.Stat(file + ".lock"); err == nil {
		t.Fatal("the lock blocks kubectl config")
	}
	h.mustRun(t, "logout")
	if _, err := os.Stat(file); err == nil {
		t.Fatal("empty admin file left behind")
	}
	if out := h.mustRunOut(t, "use", "--unset", "--print-env"); strings.TrimSpace(out) != "unset KUBECONFIG" {
		t.Fatal(out)
	}
}

func TestAdminSurvivesProjectRename(t *testing.T) {
	h, _ := adminHarness(t)
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	old, _ := h.a.Paths.ClusterFile("Default", "alpha", true)
	b, err := os.ReadFile(h.a.Paths.IndexFile())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.a.Paths.IndexFile(), []byte(strings.ReplaceAll(string(b), `"Default"`, `"Renamed"`)), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, e := h.run(credArgs("ua")...); code != 0 || !strings.Contains(out, adminCert) {
		t.Fatalf("%d %s", code, e)
	}
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	h.mustRun(t, "contexts", "remove", "alpha-admin")
	if _, err := os.Stat(old); err == nil {
		t.Fatal("the file under the old project name survived")
	}
}

func TestAdminRemovalSurvivesBrokenKubeconfig(t *testing.T) {
	for _, args := range [][]string{{"contexts", "remove", "--all"}, {"contexts", "prune"}} {
		h, file := adminHarness(t)
		h.mustRun(t, "use", "alpha", "--admin", "--print-env")
		h.setClusters(`[]`)
		if err := os.WriteFile(ctxFileOf(t, h), []byte("{not yaml"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := h.run(args...); code == 0 {
			t.Fatal("a broken kubeconfig must still be reported")
		}
		if got := adminNames(t, file); got != "" {
			t.Fatalf("%v left %s", args, got)
		}
	}
}

func TestPruneDropsLostAdmin(t *testing.T) {
	h, file := adminHarness(t)
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	h.setClusters(`[{"name":"alpha","uid":"ua","annotations":{"projectUid":"p1","permissions":"cluster.get"}}]`)
	h.mustRun(t, "contexts", "prune")
	if got := adminNames(t, file); got != "" {
		t.Fatal(got)
	}
}

func TestLogoutAllKeepRemovesOrphanAdmin(t *testing.T) {
	h, file := adminHarness(t)
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	if err := os.Remove(h.a.Paths.ConfigFile()); err != nil {
		t.Fatal(err)
	}
	h.run("logout", "--all", "--keep-contexts")
	p, _ := h.a.Paths.ClusterFile("Default", "alpha", true)
	if _, err := os.Stat(p); err == nil || adminNames(t, file) != "" {
		t.Fatal("orphan admin access survived")
	}
}

func TestCurrentIgnoresAppendedAdminFile(t *testing.T) {
	h, file := adminHarness(t)
	kc := exportValue(t, h.mustRunOut(t, "use", "alpha", "--no-context", "--print-env"))
	h.env["KUBECONFIG"] = kc + string(os.PathListSeparator) + file
	if out := h.mustRunOut(t, "current"); out != "Default/alpha (oidc)\n" {
		t.Fatal(out)
	}
}

// The real kubectl, the real binary and a server that requires the client certificate.
func TestAdminContextWithRealKubectl(t *testing.T) {
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skip("no kubectl")
	}
	dir := t.TempDir()
	build := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(dir, "kubectl-palette"), "../../cmd/kubectl-palette")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kubernetes-admin"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder})
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "hello "+r.TLS.PeerCertificates[0].Subject.CommonName)
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	h, file := adminHarness(t)
	h.f.admin = adminKubeconfigFor(srv.URL, ca, certPEM, keyPEM)
	h.mustRun(t, "use", "alpha", "--admin", "--print-env")
	run := func() (string, error) {
		cmd := exec.Command(kubectl, "--context", "alpha-admin", "get", "--raw", "/hello")
		cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir, "KUBECONFIG=" + file,
			"KUBECTL_PALETTE_HOME=" + h.a.Paths.Home, "KUBECTL_PALETTE_KUBEDIR=" + h.a.Paths.KubeDir}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run(); err != nil || !strings.Contains(out, "hello kubernetes-admin") {
		t.Fatalf("%v %s", err, out)
	}
	// kubectl can edit the list, a secret it saves stays out of the admin file, and a
	// renamed context is still ours.
	kcfg := func(kc string, args ...string) {
		t.Helper()
		cmd := exec.Command(kubectl, append([]string{"config"}, args...)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "KUBECONFIG=" + kc}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("kubectl config %v: %v %s", args, err, out)
		}
	}
	list := ctxFileOf(t, h) + string(os.PathListSeparator) + file
	kcfg(list, "set-credentials", "bob", "--token=SECRET")
	kcfg(list, "use-context", "alpha-admin")
	if b, _ := os.ReadFile(file); strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "current-context: alpha") {
		t.Fatalf("kubectl saved into the admin file:\n%s", b)
	}
	kcfg(list, "set-context", "alpha-admin", "--namespace=x")
	kcfg(file, "rename-context", "alpha-admin", "mine")
	if got := adminNames(t, file); got != "mine" {
		t.Fatal(got)
	}
	kcfg(file, "rename-context", "mine", "alpha-admin")

	h.setClusters(`[{"name":"alpha","uid":"ua","annotations":{"projectUid":"p1","permissions":"cluster.get"}}]`)
	h.mustRun(t, "sync")
	if out, err := run(); err == nil || strings.Contains(out, "hello") {
		t.Fatalf("still admin after the permission was lost: %s", out)
	}
}
