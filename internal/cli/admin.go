package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/craig-ai-tooling/kubectl-palette/internal/config"
	"github.com/craig-ai-tooling/kubectl-palette/internal/index"
	"github.com/craig-ai-tooling/kubectl-palette/internal/kubectx"
)

// adminFileListed is the admin context file when it exists and contexts are on, else "".
func (a *App) adminFileListed() string {
	f := absOr(a.Paths.AdminContextFile())
	if !a.contextsEnabled() {
		return ""
	}
	if cs, err := kubectx.ListAdmin(f); err != nil || len(cs) == 0 {
		return ""
	}
	return f
}

// defaultKubeconfigs is what kubectl reads with no $KUBECONFIG, then the context file when
// that is another one.
func (a *App) defaultKubeconfigs() []string {
	ctx := absOr(a.Paths.ContextFile())
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return []string{ctx}
	}
	def := filepath.Join(home, ".kube", "config")
	if def == ctx {
		return []string{ctx}
	}
	return []string{def, ctx}
}

// ensureDefaultExists creates an empty context file when the user has none. kubectl saves
// changes to the first listed file that exists; without one that is the admin file, and a
// `kubectl config set-credentials` would put a secret there.
func ensureDefaultExists(file string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}

// recordAdminContext adds the cluster to the admin context file and returns the context
// name, "" when there is none. path is the cached admin kubeconfig. Like recordContext, a
// failure is a warning: the cluster file still works on its own.
func (a *App) recordAdminContext(c index.Cluster, path string) string {
	if !a.contextsEnabled() {
		return ""
	}
	src, err := os.ReadFile(path)
	if err != nil {
		a.warnf("could not add an admin context for %s: %v", c.Ref(), err)
		return ""
	}
	file := a.Paths.AdminContextFile()
	others := append(a.defaultKubeconfigs(), filepath.SplitList(a.getenv("KUBECONFIG"))...)
	name, added, err := kubectx.UpsertAdmin(file, others, a.ctxEntry(c), src)
	if err != nil {
		a.warnf("could not add an admin context for %s, using its own file: %v", c.Ref(), err)
		return ""
	}
	if err := ensureDefaultExists(a.Paths.ContextFile()); err != nil {
		a.warnf("could not create %s, so kubectl config may save into %s: %v", shortPath(a.Paths.ContextFile()), shortPath(file), err)
	}
	if added {
		fmt.Fprintf(a.Stderr, "added admin context %s to %s (new terminals with the shell hook list it)\n", name, shortPath(file))
	}
	return name
}

// removeAdminContexts drops the admin contexts match accepts, with the cached admin
// kubeconfig each one hands out.
func (a *App) removeAdminContexts(match func(kubectx.AdminContext) bool) ([]kubectx.AdminContext, error) {
	removed, err := kubectx.RemoveAdmin(a.Paths.AdminContextFile(), match)
	errs := []error{err}
	for _, c := range removed {
		errs = append(errs, a.dropAdminFile(c.Entry))
	}
	return removed, errors.Join(errs...)
}

// dropAdminFile deletes a cluster's cached admin kubeconfig if it is that cluster's.
func (a *App) dropAdminFile(e kubectx.Entry) error {
	if e.Tenant != config.DefaultEntry && config.ValidEntryName(e.Tenant) != nil {
		return nil
	}
	var errs []error
	for _, p := range adminFilesFor(a.Paths.Root().ForTenant(e.Tenant), e.UID) {
		errs = append(errs, config.RemoveCluster(p))
	}
	return errors.Join(errs...)
}

// adminFilesFor finds a cluster's cached admin kubeconfigs by UID. The path holds the
// project name, which changes when a project is renamed or its name could not be read.
func adminFilesFor(p config.Paths, uid string) []string {
	var out []string
	projects, _ := os.ReadDir(p.KubeDir)
	for _, pr := range projects {
		dir := filepath.Join(p.KubeDir, pr.Name(), config.AdminDir)
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			path := filepath.Join(dir, f.Name())
			if uid != "" && strings.HasSuffix(f.Name(), ".yaml") && config.CachedUID(path) == uid {
				out = append(out, path)
			}
		}
	}
	return out
}

func (a *App) printAdminRemoved(cs []kubectx.AdminContext) {
	if len(cs) > 0 {
		fmt.Fprintf(a.Stderr, "removed %s from %s, with the cached admin kubeconfigs\n",
			plural(len(cs), "admin context", "admin contexts"), shortPath(a.Paths.AdminContextFile()))
	}
}

// adminExecCredential is an ExecCredential with a certificate. It names no expiry: the
// certificate is static, and kubectl asks again in its next process.
type adminExecCredential struct {
	APIVersion string                `json:"apiVersion"`
	Kind       string                `json:"kind"`
	Status     adminCredentialStatus `json:"status"`
}

type adminCredentialStatus struct {
	Token string `json:"token,omitempty"`
	Cert  string `json:"clientCertificateData,omitempty"`
	Key   string `json:"clientKeyData,omitempty"`
}

// adminCredential is what an admin context runs. It makes no API call itself (a stale index starts a background sync): it hands out the
// cached admin credential only while the saved login is the one the context was made for
// and the index shows the admin permission. Anything else refuses, and a lost permission
// deletes the cached file, as `use --admin` does.
func (a *App) adminCredential(args []string) error {
	fs := newFlags("admin-credential", a.Stderr)
	var e kubectx.Entry
	fs.StringVar(&e.Tenant, "tenant", "", "tenant entry the context belongs to")
	fs.StringVar(&e.IssuerID, "issuer-id", "", "id of the Palette login the context was made for")
	fs.StringVar(&e.Project, "project", "", "project of the cluster")
	fs.StringVar(&e.Cluster, "cluster", "", "cluster name")
	fs.StringVar(&e.UID, "uid", "", "cluster UID")
	if _, err := parseFlags(fs, args); err != nil {
		return flagErr(err)
	}
	if e.Tenant == "" || e.IssuerID == "" || e.UID == "" {
		return errors.New("--tenant, --issuer-id and --uid are required")
	}
	if e.Tenant != config.DefaultEntry {
		if err := config.ValidEntryName(e.Tenant); err != nil {
			return err
		}
	}
	a.Paths = a.Paths.Root().ForTenant(e.Tenant)
	cfg, err := a.Paths.Load()
	switch {
	case errors.Is(err, config.ErrNoConfig):
		return errors.New("run: " + a.loginHint())
	case err != nil:
		return err
	case config.IssuerID(cfg.Issuer) != e.IssuerID:
		return issuerMismatchErr(e.Tenant)
	}
	again := fmt.Sprintf("run: kubectl palette use %s/%s --admin --tenant %s", e.Project, e.Cluster, e.Tenant)
	idx, err := index.Load(a.Paths.IndexFile())
	if err != nil {
		return fmt.Errorf("the cluster index cannot be read (%v): %s", err, again)
	}
	var c index.Cluster
	found := false
	for _, k := range idx.Clusters {
		if k.UID == e.UID {
			c, found = k, true
		}
	}
	a.maybeBackgroundSync(idx)
	if !found || !c.CanAdmin() {
		if err := a.dropAdminFile(e); err != nil {
			return fmt.Errorf("you no longer hold %s on %s/%s and the cached admin kubeconfig could not be removed: %w", index.AdminPermission, e.Project, e.Cluster, err)
		}
		return fmt.Errorf("you do not hold %s on %s/%s, or the cluster is gone", index.AdminPermission, e.Project, e.Cluster)
	}
	again = fmt.Sprintf("run: kubectl palette use %s --admin --tenant %s", c.Ref(), e.Tenant)
	paths := adminFilesFor(a.Paths, c.UID)
	if len(paths) == 0 {
		return fmt.Errorf("no cached admin kubeconfig for %s: %s", c.Ref(), again)
	}
	path := paths[0]
	// A file from before a project rename can linger. Prefer the one `use` keeps current.
	if cur, err := a.Paths.ClusterFile(c.Project, c.Name, true); err == nil && config.CachedUID(cur) == c.UID {
		path = cur
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("no cached admin kubeconfig for %s: %s", c.Ref(), again)
	}
	cert, key, tok, err := kubectx.AdminCredential(src)
	if err != nil {
		return err
	}
	return json.NewEncoder(a.Stdout).Encode(adminExecCredential{
		APIVersion: "client.authentication.k8s.io/v1beta1", Kind: "ExecCredential",
		Status: adminCredentialStatus{Token: tok, Cert: string(cert), Key: string(key)},
	})
}

// currentAdmin finds a pinned terminal's context among the admin contexts.
func (a *App) currentAdmin(name string, files []string) (kubectx.AdminContext, bool) {
	f := absOr(a.Paths.AdminContextFile())
	for _, p := range files {
		if absOr(p) != f {
			continue
		}
		cs, err := kubectx.ListAdmin(f)
		if err != nil {
			break
		}
		for _, c := range cs {
			if c.Context == name {
				return c, true
			}
		}
	}
	return kubectx.AdminContext{}, false
}

// adminKubeconfigList is the $KUBECONFIG of a terminal that targets no cluster but still
// lists the admin contexts.
func (a *App) adminKubeconfigList(adminFile string) string {
	return strings.Join(append(a.defaultKubeconfigs(), adminFile), string(os.PathListSeparator))
}
