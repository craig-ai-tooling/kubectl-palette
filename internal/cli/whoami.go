package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/craig-ai-tooling/kubectl-palette/internal/index"
	"github.com/craig-ai-tooling/kubectl-palette/internal/palette"
	"github.com/craig-ai-tooling/kubectl-palette/internal/session"
)

// whenFormat is the date form used in output: month/day/year with a 24-hour local time.
const whenFormat = "1/2/06 15:04 MST"

// age prints a duration to the precision a person needs: minutes, hours or days.
func age(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// whoami shows which Palette user the selected tenant entry is logged in as. The rows read
// from disk are printed even when Palette no longer accepts the session, so it still shows
// whose it was.
// It never logs in and never prints a token.
func (a *App) whoami(ctx context.Context, args []string) error {
	fs := newFlags("whoami", a.Stderr)
	tenant := fs.String("tenant", "", "tenant entry to inspect (default: the selected one)")
	if _, err := parseFlags(fs, args); err != nil {
		return flagErr(err)
	}
	if err := a.selectTenant(*tenant); err != nil {
		return err
	}
	cfg, err := a.Paths.Load()
	if err != nil {
		return err
	}
	sess, err := a.sessionMgr().Load()
	if err != nil || sess.RefreshToken == "" {
		if err == nil || errors.Is(err, session.ErrNoSession) {
			return fmt.Errorf("not logged in to tenant entry %s: run: %s", a.Paths.Entry(), a.loginHint())
		}
		return err
	}

	// The one Palette call, made before anything is printed. A rejected token is renewed
	// the way every other command renews it, which replaces the saved session, so the
	// session is read again afterwards and the rows describe the one Palette answered.
	var me palette.Me
	cl, err := a.apiClient()
	if err == nil {
		me, err = cl.Me(ctx)
	}
	if s, lerr := a.sessionMgr().Load(); lerr == nil && s.RefreshToken != "" {
		sess = s
	}

	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	row := func(k, v string) { fmt.Fprintf(tw, "%s:\t%s\n", k, v) }
	row("tenant entry", a.Paths.Entry())
	row("server", serverHost(cfg))
	if email, groups, err := session.Identity(sess.IDToken); err == nil && email != "" {
		g := "none"
		if len(groups) > 0 {
			g = strings.Join(groups, ", ")
		}
		row("clusters see", "user "+email)
		row("groups", g)
	}
	if exp, err := session.Expiry(sess.RefreshToken); err == nil {
		state := "expires"
		if !exp.After(a.now()) {
			state = "expired"
		}
		row("session", state+" "+exp.Local().Format(whenFormat))
	}
	switch idx, err := index.Load(a.Paths.IndexFile()); {
	case err == nil:
		row("index", fmt.Sprintf("%d clusters, built %s (%s ago)", len(idx.Clusters),
			idx.UpdatedAt.Local().Format(whenFormat), age(a.now().Sub(idx.UpdatedAt))))
	case errors.Is(err, index.ErrNoIndex):
		row("index", "none yet (run: kubectl palette sync)")
	default:
		row("index", "unreadable: "+err.Error())
	}
	if err == nil {
		name := strings.TrimSpace(me.FirstName + " " + me.LastName)
		if name != "" {
			name += " "
		}
		row("palette user", fmt.Sprintf("%s<%s>", name, me.Email))
		row("org", fmt.Sprintf("%s (tenant %s)", me.OrgName, me.TenantUID))
		scope := "none: project access only"
		if me.TenantPermissions > 0 {
			scope = fmt.Sprintf("%d permissions", me.TenantPermissions)
		}
		row("tenant scope", scope)
		row("projects", fmt.Sprintf("%d with access, %s assigned directly", me.Projects, plural(me.Roles, "role", "roles")))
	}
	if ferr := tw.Flush(); ferr != nil {
		return ferr
	}
	if errors.Is(err, session.ErrSessionGone) || errors.Is(err, palette.ErrRejected) {
		return fmt.Errorf("the saved session is no longer accepted by Palette, so what is shown comes from the saved login: run: %s", a.loginHint())
	}
	if err != nil {
		return fmt.Errorf("ask Palette who this session is: %w", err)
	}
	return nil
}
