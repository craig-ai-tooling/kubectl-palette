package kubectx

import (
	"errors"
	"fmt"
	"os"
	"sort"

	"k8s.io/client-go/tools/clientcmd/api"
)

// Admin contexts live in a kubeconfig of their own, never in the user's. Like the OIDC
// contexts they hold no credential: the user entry runs `kubectl-palette admin-credential`,
// which checks the admin permission before it hands kubectl the cached certificate. The
// exec args say which cluster an entry is for, so the file needs no registry.

// AdminCommand is the plugin command an admin user entry runs.
const AdminCommand = "admin-credential"

// AdminSuffix ends every admin context name, so admin access is visible in the name.
const AdminSuffix = "-admin"

// AdminContext is one context of the admin file.
type AdminContext struct {
	Entry
	Context string
}

func adminArgs(e Entry) []string {
	return []string{AdminCommand, "--tenant", e.Tenant, "--issuer-id", e.IssuerID,
		"--project", e.Project, "--cluster", e.Cluster, "--uid", e.UID}
}

// adminEntry reads the cluster back from an entry this package wrote. Anything else in the
// file, including an entry the user changed, is not ours.
func adminEntry(cfg *api.Config, name string) (Entry, bool) {
	c := cfg.Contexts[name]
	if c == nil || c.Cluster != name || c.AuthInfo != name || cfg.Clusters[name] == nil {
		return Entry{}, false
	}
	u := cfg.AuthInfos[name]
	if u == nil || u.Exec == nil || u.Exec.Command != ExecCommand || len(u.Exec.Args) != 11 {
		return Entry{}, false
	}
	g := u.Exec.Args
	e := Entry{Tenant: g[2], IssuerID: g[4], Project: g[6], Cluster: g[8], UID: g[10]}
	for i, want := range adminArgs(e) {
		if g[i] != want {
			return Entry{}, false
		}
	}
	return e, true
}

func listAdmin(cfg *api.Config) []AdminContext {
	var out []AdminContext
	for n := range cfg.Contexts {
		if e, ok := adminEntry(cfg, n); ok {
			out = append(out, AdminContext{Entry: e, Context: n})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Context < out[j].Context })
	return out
}

// ListAdmin returns the admin contexts in file, sorted. A missing file has none.
func ListAdmin(file string) ([]AdminContext, error) {
	cfg, err := loadKubeconfig(file)
	if err != nil {
		return nil, err
	}
	return listAdmin(cfg), nil
}

// AdminCredential returns the client certificate and key, or the token, of an admin
// kubeconfig.
func AdminCredential(source []byte) (cert, key []byte, token string, err error) {
	_, u, _, err := parseSource(source)
	if err != nil {
		// The parse error can quote the file, which holds credentials.
		return nil, nil, "", errors.New("the admin kubeconfig cannot be read")
	}
	switch {
	case len(u.ClientCertificateData) > 0 && len(u.ClientKeyData) > 0:
		return u.ClientCertificateData, u.ClientKeyData, "", nil
	case u.Token != "":
		return nil, nil, u.Token, nil
	}
	return nil, nil, "", errors.New("the admin kubeconfig holds no client certificate or token")
}

// UpsertAdmin adds or refreshes the admin context of e in file and returns its name. source
// is the cluster's admin kubeconfig; only its cluster entry is copied. The other kubeconfig
// in the same $KUBECONFIG list is sharedFile: its names are never reused, because kubectl
// merges the files and the first one wins.
func UpsertAdmin(file, sharedFile string, e Entry, source []byte) (name string, added bool, err error) {
	e.Tenant = normTenant(e.Tenant)
	if e.UID == "" || e.Cluster == "" || e.IssuerID == "" {
		return "", false, errors.New("entry needs a cluster name, a UID and an issuer id")
	}
	if _, _, _, err := AdminCredential(source); err != nil {
		return "", false, err
	}
	src, _, ns, err := parseSource(source)
	if err != nil {
		return "", false, errors.New("the admin kubeconfig cannot be read")
	}
	unlock, err := lockRegistry(file)
	if err != nil {
		return "", false, err
	}
	defer unlock()
	cfg, err := loadKubeconfig(file)
	if err != nil {
		return "", false, err
	}
	shared, err := loadKubeconfig(sharedFile)
	if err != nil {
		shared = api.NewConfig() // not ours to fix, and nothing is written to it
	}
	for _, c := range listAdmin(cfg) {
		if c.Tenant == e.Tenant && c.UID == e.UID && shared.Contexts[c.Context] == nil &&
			shared.Clusters[c.Context] == nil && shared.AuthInfos[c.Context] == nil {
			name = c.Context
		}
	}
	if name == "" {
		added = true
		taken := func(n string) bool {
			for _, k := range []*api.Config{cfg, shared} {
				if k.Contexts[n] != nil || k.Clusters[n] != nil || k.AuthInfos[n] != nil {
					return true
				}
			}
			return false
		}
		cands := candidates(e)
		for _, c := range cands {
			if !taken(c + AdminSuffix) {
				name = c + AdminSuffix
				break
			}
		}
		for i := 2; name == ""; i++ {
			if n := fmt.Sprintf("%s-%d%s", cands[len(cands)-1], i, AdminSuffix); !taken(n) {
				name = n
			}
		}
	}
	cl := src.DeepCopy()
	cl.LocationOfOrigin = ""
	cfg.Clusters[name] = cl
	cfg.AuthInfos[name] = &api.AuthInfo{Exec: &api.ExecConfig{
		APIVersion: "client.authentication.k8s.io/v1beta1", Command: ExecCommand, Args: adminArgs(e),
		InteractiveMode: api.NeverExecInteractiveMode,
	}}
	if old := cfg.Contexts[name]; old != nil {
		ns = old.Namespace
	}
	cfg.Contexts[name] = &api.Context{Cluster: name, AuthInfo: name, Namespace: ns}
	return name, added, saveKubeconfigFn(file, cfg)
}

// RemoveAdmin deletes the admin contexts match accepts and returns them.
func RemoveAdmin(file string, match func(AdminContext) bool) ([]AdminContext, error) {
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	unlock, err := lockRegistry(file)
	if err != nil {
		return nil, err
	}
	defer unlock()
	cfg, err := loadKubeconfig(file)
	if err != nil {
		return nil, err
	}
	var out []AdminContext
	for _, c := range listAdmin(cfg) {
		if !match(c) {
			continue
		}
		delete(cfg.Contexts, c.Context)
		delete(cfg.AuthInfos, c.Context)
		if !clusterUsed(cfg, c.Context) {
			delete(cfg.Clusters, c.Context)
		}
		if cfg.CurrentContext == c.Context {
			cfg.CurrentContext = ""
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, nil
	}
	if err := saveKubeconfigFn(file, cfg); err != nil {
		return nil, err
	}
	return out, nil
}
