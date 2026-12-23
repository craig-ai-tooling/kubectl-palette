package kubectx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"k8s.io/client-go/tools/clientcmd/api"
)

// Admin contexts live in a kubeconfig of their own, never in the user's. Like the OIDC
// contexts they hold no credential: the user entry runs `kubectl-palette admin-credential`,
// which checks the admin permission before it hands kubectl the cached certificate. The
// exec args say which cluster an entry is for, so the file needs no registry.

// AdminCommand is the plugin command an admin user entry runs.
const AdminCommand = "admin-credential"

// AdminFileName is the admin context file, next to the registry.
const AdminFileName = "admin-contexts.yaml"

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

// adminID names the cluster and user entries. kubectl merges files entry by entry, so a
// plain name could pair our user with another file's server. No other tool uses this form.
func adminID(e Entry) string { return "palette-admin:" + e.Tenant + ":" + e.UID }

// adminLock is not <file>.lock: kubectl creates and removes that one itself.
func adminLock(file string) string {
	return filepath.Join(filepath.Dir(file), ".admin-contexts")
}

// adminEntry reads the cluster back from an entry this package wrote, also when the user
// renamed the context. Anything else in the file is not ours.
func adminEntry(cfg *api.Config, name string) (Entry, bool) {
	c := cfg.Contexts[name]
	if c == nil || c.Cluster != c.AuthInfo {
		return Entry{}, false
	}
	u := cfg.AuthInfos[c.AuthInfo]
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
	return e, c.AuthInfo == adminID(e)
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
// is the cluster's admin kubeconfig; only its cluster entry is copied. others are the
// kubeconfigs kubectl may merge with file: their context names are never reused.
func UpsertAdmin(file string, others []string, e Entry, source []byte) (name string, added bool, err error) {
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
	unlock, err := lockRegistry(adminLock(file))
	if err != nil {
		return "", false, err
	}
	defer unlock()
	unlockKube, err := lockKubeconfig(file)
	if err != nil {
		return "", false, err
	}
	defer unlockKube()
	cfg, err := loadKubeconfig(file)
	if err != nil {
		return "", false, err
	}
	used := map[string]bool{}
	for _, o := range others {
		if absPath(o) == absPath(file) {
			continue
		}
		if k, err := loadKubeconfig(o); err == nil {
			for n := range k.Contexts {
				used[n] = true
			}
		}
	}
	for _, c := range listAdmin(cfg) {
		if c.Tenant != e.Tenant || c.UID != e.UID {
			continue
		}
		if used[c.Context] {
			// Another file took the name since. kubectl would pick that one.
			delete(cfg.Contexts, c.Context)
			continue
		}
		name, ns = c.Context, cfg.Contexts[c.Context].Namespace
	}
	if name == "" {
		added = true
		taken := func(n string) bool { return used[n] || cfg.Contexts[n] != nil }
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
	id := adminID(e)
	cl := src.DeepCopy()
	cl.LocationOfOrigin = ""
	cfg.Clusters[id] = cl
	cfg.AuthInfos[id] = &api.AuthInfo{Exec: &api.ExecConfig{
		APIVersion: "client.authentication.k8s.io/v1beta1", Command: ExecCommand, Args: adminArgs(e),
		InteractiveMode: api.NeverExecInteractiveMode,
	}}
	cfg.Contexts[name] = &api.Context{Cluster: id, AuthInfo: id, Namespace: ns}
	// Every hooked shell lists this file. A current-context in it would start them as admin.
	cfg.CurrentContext = ""
	return name, added, saveKubeconfigFn(file, cfg)
}

// RemoveAdmin deletes the admin contexts match accepts and returns them. A file with
// nothing left in it is deleted.
func RemoveAdmin(file string, match func(AdminContext) bool) ([]AdminContext, error) {
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	unlock, err := lockRegistry(adminLock(file))
	if err != nil {
		return nil, err
	}
	defer unlock()
	unlockKube, err := lockKubeconfig(file)
	if err != nil {
		return nil, err
	}
	defer unlockKube()
	cfg, err := loadKubeconfig(file)
	if err != nil {
		return nil, err
	}
	var out []AdminContext
	for _, c := range listAdmin(cfg) {
		if match(c) {
			delete(cfg.Contexts, c.Context)
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	for _, c := range out {
		id := adminID(c.Entry)
		delete(cfg.AuthInfos, id)
		if !clusterUsed(cfg, id) {
			delete(cfg.Clusters, id)
		}
	}
	cfg.CurrentContext = ""
	if len(cfg.Contexts)+len(cfg.Clusters)+len(cfg.AuthInfos) == 0 {
		err = os.Remove(file)
	} else {
		err = saveKubeconfigFn(file, cfg)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}
