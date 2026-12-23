package cli

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"

	"github.com/craig-ai-tooling/kubectl-palette/internal/config"
	"github.com/craig-ai-tooling/kubectl-palette/internal/kubeconfig"
	"github.com/craig-ai-tooling/kubectl-palette/internal/oidc"
	"github.com/craig-ai-tooling/kubectl-palette/internal/palette"
	"github.com/craig-ai-tooling/kubectl-palette/internal/session"
)

// loginFlags are the parsed flags of `login`.
type loginFlags struct {
	fromKC, issuer, clientID, clientSecret, apiURL string
	importDir, bootstrap                           string
	server, tenant, name, caFile                   string
	noBrowser, noContexts                          bool
}

// legacy reports whether the flags are the original bootstrap form. That form configures
// one entry directly from an issuer and client id, with no discovery.
func (f loginFlags) legacy() bool {
	return f.fromKC != "" || f.issuer != "" || f.clientID != "" || f.bootstrap != "" || f.importDir != ""
}

func (a *App) login(ctx context.Context, args []string) error {
	fs := newFlags("login", a.Stderr)
	var f loginFlags
	fs.StringVar(&f.fromKC, "from-kubeconfig", "", "read issuer, client id and secret from a Palette OIDC kubeconfig")
	fs.StringVar(&f.issuer, "issuer", "", "OIDC issuer URL")
	fs.StringVar(&f.clientID, "client-id", "", "OIDC client id")
	fs.StringVar(&f.clientSecret, "client-secret", "", "OIDC client secret (optional)")
	fs.StringVar(&f.apiURL, "api-url", "", "Palette API URL (default: the issuer's scheme and host)")
	fs.BoolVar(&f.noBrowser, "no-browser", false, "print the login URL without opening a browser")
	fs.BoolVar(&f.noContexts, "no-contexts", false, "do not add the tenant's clusters as contexts in your kubeconfig")
	fs.StringVar(&f.importDir, "import-kubelogin-cache", "", "")
	fs.StringVar(&f.bootstrap, "bootstrap-json", "", "")
	fs.StringVar(&f.server, "server", "", "Palette server URL, for example https://palette.example.com. There is no built-in default")
	fs.StringVar(&f.tenant, "tenant", "", "org name or tenant UID to log in to, or a saved tenant entry to log in to again")
	fs.StringVar(&f.name, "name", "", "name of the saved tenant entry (default: the org name)")
	fs.StringVar(&f.caFile, "ca-file", "", "PEM file with an extra CA to trust for this tenant")
	// Help is the only time the server fallback is worth a config read.
	fs.Usage = func() {
		fs.Lookup("server").Usage += "\n" + a.serverFallback()
		printFlags(fs)
	}
	if _, err := parseFlags(fs, args); err != nil {
		return flagErr(err)
	}
	root := a.Paths.Root()
	entries := root.Entries()
	if f.caFile != "" {
		abs, err := absPath(f.caFile)
		if err != nil {
			return err
		}
		f.caFile = abs
	}
	legacy := f.legacy()
	if legacy && (f.server != "" || f.tenant != "") {
		return errors.New("--server and --tenant cannot be combined with --from-kubeconfig, --issuer, --client-id, --bootstrap-json or --import-kubelogin-cache")
	}
	if f.server == "" && !legacy {
		// The environment supplies a server only when there is nothing saved to log in to again.
		if env := a.getenv(config.EnvServer); env != "" && (len(entries) == 0 || (f.tenant != "" && !contains(entries, f.tenant))) {
			f.server = env
		}
	}
	if f.server != "" {
		return a.loginServer(ctx, root, f)
	}

	name := f.name
	switch {
	case legacy:
		if name == "" {
			name = config.DefaultEntry
		}
		if name != config.DefaultEntry {
			if err := config.ValidEntryName(name); err != nil {
				return err
			}
		}
	case f.tenant != "":
		m, ok := config.MatchEntry(entries, f.tenant)
		if !ok {
			return fmt.Errorf("no saved tenant %q (saved: %s). To add it, run: kubectl palette login --server <url> --tenant %s", f.tenant, strings.Join(entries, ", "), f.tenant)
		}
		name = m
	case name != "":
		m, ok := config.MatchEntry(entries, name)
		if !ok {
			return unknownEntryErr(name, entries)
		}
		name = m
	default:
		n, err := a.pickEntry("")
		if err != nil {
			return err
		}
		name = n
	}
	a.Paths = root.ForTenant(name)
	return a.loginSaved(ctx, root, f)
}

// loginSaved logs in to the entry a.Paths points at, from its saved config plus whatever
// the flags add. This is the original bootstrap login. A different issuer means a different
// Palette installation, so the entry's old session, index and cluster files are wiped.
func (a *App) loginSaved(ctx context.Context, root config.Paths, f loginFlags) error {
	cfg, err := a.Paths.Load()
	if err != nil && !errors.Is(err, config.ErrNoConfig) {
		return err
	}
	oldIssuer := cfg.Issuer
	apiExplicit := f.apiURL != ""
	if f.bootstrap != "" {
		b, err := os.ReadFile(f.bootstrap)
		if err != nil {
			return err
		}
		var raw map[string]string
		if err := json.Unmarshal(b, &raw); err != nil {
			return fmt.Errorf("parse %s: %w", f.bootstrap, err)
		}
		cfg.Issuer, cfg.ClientID, cfg.ClientSecret, cfg.APIURL = raw["issuer"], raw["client_id"], raw["client_secret"], raw["api"]
		apiExplicit = apiExplicit || raw["api"] != ""
	}
	if f.fromKC != "" {
		b, err := os.ReadFile(f.fromKC)
		if err != nil {
			return err
		}
		o, err := kubeconfig.ParseOIDC(b)
		if err != nil {
			return fmt.Errorf("%s: %w", f.fromKC, err)
		}
		cfg.Issuer, cfg.ClientID, cfg.ClientSecret = o.Issuer, o.ClientID, o.ClientSecret
	}
	for _, o := range []struct {
		dst *string
		v   string
	}{
		{&cfg.Issuer, f.issuer}, {&cfg.ClientID, f.clientID}, {&cfg.ClientSecret, f.clientSecret},
		{&cfg.APIURL, f.apiURL}, {&cfg.CAFile, f.caFile},
	} {
		if o.v != "" {
			*o.dst = o.v
		}
	}
	// A different issuer is a different Palette installation. Keeping the saved API URL would
	// send the new refresh token to the old one, so derive it again.
	issuerChanged := oldIssuer != "" && !sameIssuer(cfg.Issuer, oldIssuer)
	if issuerChanged {
		cfg.Org, cfg.Server = "", ""
		if !apiExplicit {
			cfg.APIURL = deriveAPIURL(cfg.Issuer)
		}
	}
	if cfg.APIURL == "" {
		cfg.APIURL = deriveAPIURL(cfg.Issuer)
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	for _, u := range []struct{ what, url string }{{"issuer", cfg.Issuer}, {"API URL", cfg.APIURL}} {
		if err := palette.CheckHTTPS(u.what, u.url); err != nil {
			return err
		}
	}
	hc, err := a.httpFor(cfg)
	if err != nil {
		return err
	}

	m := a.sessionMgr()
	var sess session.Session
	if f.importDir != "" {
		sess, err = importKubeloginCache(f.importDir)
		if err != nil {
			return err
		}
		_, ep, err := oidc.Discover(ctx, cfg.Issuer, hc)
		if err != nil {
			return err
		}
		cfg.AuthURL, cfg.TokenURL = ep.AuthURL, ep.TokenURL
	} else {
		sess, cfg, err = a.browserLogin(ctx, cfg, hc, f.noBrowser)
		if err != nil {
			return err
		}
	}
	if issuerChanged {
		if err := a.wipeState(m); err != nil {
			return fmt.Errorf("issuer changed from %s to %s and the old state could not be removed, nothing was saved: %w", oldIssuer, cfg.Issuer, err)
		}
		n := a.removeEntryContexts(a.Paths.Entry())
		fmt.Fprintf(a.Stderr, "issuer changed: removed the old session, index, cached kubeconfigs and %s\n", plural(n, "context", "contexts"))
	}
	return a.finishLogin(ctx, root, cfg, sess, f.noContexts)
}

// sshHint is printed on a machine with no browser. 8000 is the first default login port.
const sshHint = "No browser here? From your own machine, forward the login port, then open the URL there: ssh -L 8000:localhost:8000 <this host> (use the port shown in the URL's redirect_uri)."

func (a *App) browserLogin(ctx context.Context, cfg config.Config, hc *http.Client, noBrowser bool) (session.Session, config.Config, error) {
	headless := noBrowser || oidc.Headless(runtime.GOOS, a.getenv)
	o := oidc.LoginOptions{Cfg: cfg, HTTP: hc, Ports: a.LoginPorts, Out: a.Stderr}
	if !headless {
		o.OpenBrowser = a.OpenBrowser
	} else {
		o.Hint = sshHint
	}
	// Paste-back works wherever there is a terminal, also next to an opened browser.
	if a.StdinIsTTY && a.Stdin != nil {
		o.In = a.Stdin
	}
	login := a.Login
	if login == nil {
		login = oidc.Login
	}
	return login(ctx, o)
}

// finishLogin saves the entry a.Paths points at, makes it active and builds its index.
func (a *App) finishLogin(ctx context.Context, root config.Paths, cfg config.Config, sess session.Session, noContexts bool) error {
	if !contains(root.Entries(), a.Paths.Entry()) {
		// A brand-new entry. Contexts left from an earlier entry of the same name belong to
		// another login and must not be reachable through this one.
		if n := a.removeEntryContexts(a.Paths.Entry()); n > 0 {
			fmt.Fprintf(a.Stderr, "removed %s left from an earlier tenant entry named %s\n", plural(n, "context", "contexts"), a.Paths.Entry())
		}
	}
	if err := a.saveLogin(cfg, sess); err != nil {
		return err
	}
	if err := root.SetActive(a.Paths.Entry()); err != nil {
		return err
	}
	start := a.now()
	idx, err := a.buildIndex(ctx)
	if err != nil {
		return fmt.Errorf("logged in, but building the cluster index failed (run: kubectl palette sync): %w", err)
	}
	fmt.Fprintf(a.Stderr, "logged in; indexed %d clusters in %.1fs\n", len(idx.Clusters), a.now().Sub(start).Seconds())
	a.noteEmptyIndex(idx)
	fmt.Fprintf(a.Stderr, "active tenant: %s\n", a.Paths.Entry())
	a.autoContexts(ctx, idx, noContexts)
	if len(idx.Clusters) == 1 {
		c := idx.Clusters[0]
		path, fetched, err := a.ensureKubeconfig(ctx, c, false, false)
		if err != nil {
			fmt.Fprintf(a.Stderr, "one cluster found (%s) but its kubeconfig could not be prepared: %v\n", c.Ref(), err)
			return nil
		}
		if !noContexts {
			a.recordContext(c, path, fetched, false)
		}
		fmt.Fprintf(a.Stderr, "one cluster found and selected: %s. Run: kubectl palette use\n", c.Ref())
	}
	return nil
}

// saveLogin writes the config and session of a new login. It holds the session lock: a refresh
// of the previous session that is in flight finishes first, so it cannot write that session
// back over the new one, which may belong to another user.
func (a *App) saveLogin(cfg config.Config, sess session.Session) error {
	lk, err := session.LockFile(a.Paths.SessionLock())
	if err != nil {
		return fmt.Errorf("lock session: %w", err)
	}
	defer lk.Unlock()
	if err := a.Paths.Save(cfg); err != nil {
		return err
	}
	return a.sessionMgr().Save(sess)
}

// loginServer resolves a server URL and tenant to an issuer, then logs in. It never wipes
// another entry: a name that already holds a different issuer is an error.
func (a *App) loginServer(ctx context.Context, root config.Paths, f loginFlags) error {
	hc, err := a.httpWithCA(f.caFile)
	if err != nil {
		return err
	}
	res, err := palette.Resolve(ctx, hc, f.server, f.tenant)
	var noUID *palette.NoUIDError
	if errors.As(err, &noUID) {
		uid, lerr := a.lookupTenantUID(ctx, root, hc, noUID)
		if lerr != nil {
			return lerr
		}
		fmt.Fprintf(a.Stderr, "tenant %s has UID %s. Next time: kubectl palette login --server %s --tenant %s\n", noUID.Org, uid, noUID.OrgBase, uid)
		res, err = palette.ResolveHidden(ctx, hc, f.server, noUID, uid)
	}
	if err != nil {
		return caHint(err, f.caFile)
	}
	cfg := config.Config{
		Issuer: res.Issuer, ClientID: res.UID, ClientSecret: f.clientSecret, APIURL: res.APIURL,
		Org: res.Org, Server: res.Server, CAFile: f.caFile,
	}
	if f.apiURL != "" {
		cfg.APIURL = f.apiURL
		if err := palette.CheckHTTPS("--api-url", cfg.APIURL); err != nil {
			return err
		}
	}
	name := f.name
	if name == "" {
		// Logging in again to a tenant that already has an entry reuses that entry, whatever
		// it is called, so one tenant never ends up with two sessions by accident.
		for _, e := range root.Entries() {
			if old, err := root.ForTenant(e).Load(); err == nil && sameIssuer(old.Issuer, cfg.Issuer) {
				name = e
				break
			}
		}
	}
	if name == "" {
		// Entry names are lowercase: they become directory names.
		name = strings.ToLower(res.Org)
	}
	if name != "" {
		if err := checkEntry(root, name, cfg.Issuer); err != nil {
			return err
		}
	}
	sess, cfg, err := a.browserLogin(ctx, cfg, hc, f.noBrowser)
	if err != nil {
		return err
	}
	if name == "" {
		// Only the UID was given. The session knows which org it belongs to.
		name = config.DefaultEntry
		c := &palette.Client{BaseURL: cfg.APIURL, HTTP: hc, Token: func() (string, error) { return sess.RefreshToken, nil }}
		if me, err := c.Me(ctx); err == nil && me.OrgName != "" {
			name, cfg.Org = strings.ToLower(me.OrgName), me.OrgName
		}
		if err := checkEntry(root, name, cfg.Issuer); err != nil {
			return err
		}
	}
	a.Paths = root.ForTenant(name)
	return a.finishLogin(ctx, root, cfg, sess, f.noContexts)
}

// caHint adds the way out to a certificate the system does not trust, which is what a
// first login to a self-hosted Palette with a private CA ends in.
func caHint(err error, caFile string) error {
	var ce *tls.CertificateVerificationError
	if !errors.As(err, &ce) {
		return err
	}
	if caFile != "" {
		return fmt.Errorf("%w\n%s does not cover this server's certificate: --ca-file needs the CA that signed it", err, caFile)
	}
	return fmt.Errorf("%w\nIf this Palette uses a private CA, pass it with --ca-file <pem>", err)
}

// checkEntry validates an entry name and refuses to reuse one that holds another issuer.
func checkEntry(root config.Paths, name, issuer string) error {
	if name != config.DefaultEntry {
		if err := config.ValidEntryName(name); err != nil {
			return fmt.Errorf("%w: pass --name <entry name>", err)
		}
	}
	if !contains(root.Entries(), name) {
		return nil
	}
	old, err := root.ForTenant(name).Load()
	if err != nil {
		return err
	}
	if !sameIssuer(old.Issuer, issuer) {
		return fmt.Errorf("tenant entry %q already holds a different login (%s): pass --name <entry name> to keep both", name, old.Issuer)
	}
	return nil
}

// wipeState removes everything tied to the previous installation: session, index and every
// cached cluster file, OIDC and admin.
func (a *App) wipeState(m *session.Manager) error {
	errs := []error{m.Delete()}
	for _, p := range []string{a.Paths.IndexFile(), a.Paths.IndexLock()} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	_, cerrs := a.clearClusterFiles(false)
	return errors.Join(append(errs, cerrs...)...)
}

// serverFallback says, for login --help, which server a login without --server reaches.
// It mirrors login: $KUBECTL_PALETTE_SERVER is used only when no tenant is saved, and a
// saved tenant is logged in to again at the server it recorded.
func (a *App) serverFallback() string {
	root := a.Paths.Root()
	if len(root.Entries()) == 0 {
		if env := a.getenv(config.EnvServer); env != "" {
			return fmt.Sprintf("without it: $%s, currently %s", config.EnvServer, env)
		}
		return fmt.Sprintf("without it: $%s, currently unset, and no tenant is saved, so login fails", config.EnvServer)
	}
	name, err := a.pickEntry("")
	if err != nil {
		return "without it: the selected saved tenant's server; none is selected (run: kubectl palette tenants)"
	}
	cfg, err := root.ForTenant(name).Load()
	server := cfg.Server
	if err != nil || server == "" {
		server = cfg.APIURL
	}
	if server == "" {
		return fmt.Sprintf("without it: saved tenant %q, which recorded no server", name)
	}
	return fmt.Sprintf("without it: saved tenant %q at %s", name, server)
}

// lookupTenantUID finds the UID of a tenant that does not publish it. It first asks with a
// session already saved for the same installation, through the console's tenant switch,
// then asks for an email and password when someone is at the terminal. The session token
// either step gets is used for one /v1/users/me call and then dropped; the password is
// never stored or printed.
func (a *App) lookupTenantUID(ctx context.Context, root config.Paths, hc *http.Client, e *palette.NoUIDError) (string, error) {
	saved := a.Paths
	defer func() { a.Paths = saved }()
	for _, name := range root.Entries() {
		a.Paths = root.ForTenant(name)
		cfg, err := a.Paths.Load()
		if err != nil || !e.SameInstall(cfg.Issuer) {
			continue
		}
		c, err := a.apiClient()
		if err != nil {
			continue
		}
		tok, err := c.SwitchOrg(ctx, e.Org)
		if err != nil {
			fmt.Fprintf(a.Stderr, "could not switch to %s with saved tenant %s: %v\n", e.Org, name, err)
			continue
		}
		// The saved entry's client carries that entry's CA, which the login's own may not.
		if uid, err := meUID(ctx, c.HTTP, cfg.APIURL, tok, e.Org); err == nil {
			return uid, nil
		}
	}
	if !a.StdinIsTTY || !a.StderrIsTTY || a.ReadPassword == nil {
		return "", e
	}
	fmt.Fprintf(a.Stderr, "%s does not publish its tenant UID. Sign in with your %s password to look it up (it is used once and not saved).\n", e.Org, e.Org)
	fmt.Fprintf(a.Stderr, "Email: ")
	var email string
	if _, err := fmt.Fscanln(a.Stdin, &email); err != nil || email == "" {
		return "", e
	}
	fmt.Fprintf(a.Stderr, "Password: ")
	pw, err := a.ReadPassword()
	fmt.Fprintln(a.Stderr)
	if err != nil || pw == "" {
		return "", e
	}
	tok, err := palette.Authenticate(ctx, hc, e.OrgBase, email, pw, e.Org)
	if err != nil {
		return "", err
	}
	return meUID(ctx, hc, e.OrgBase, tok, e.Org)
}

// meUID reads the tenant UID from /v1/users/me and checks the session is in org.
func meUID(ctx context.Context, hc *http.Client, base, tok, org string) (string, error) {
	me, err := palette.MeWith(ctx, hc, base, tok)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(me.OrgName, org) || !palette.IsTenantUID(me.TenantUID) {
		return "", fmt.Errorf("the session is for org %q, not %q", me.OrgName, org)
	}
	return me.TenantUID, nil
}
