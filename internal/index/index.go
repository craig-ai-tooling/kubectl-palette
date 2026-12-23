// Package index is the local cache of cluster names. Completion, the picker and name
// resolution read only this file.
package index

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/craig-ai-tooling/kubectl-palette/internal/config"
	"github.com/craig-ai-tooling/kubectl-palette/internal/palette"
)

// StaleAfter is the age after which a command starts a background refresh.
const StaleAfter = 10 * time.Minute

// AdminPermission is the annotation entry that allows an admin kubeconfig download.
const AdminPermission = "cluster.adminKubeconfigDownload"

// Cluster is one entry in the index.
type Cluster struct {
	Name        string   `json:"name"`
	UID         string   `json:"uid"`
	ProjectUID  string   `json:"project_uid"`
	Project     string   `json:"project"`
	Permissions []string `json:"permissions,omitempty"`
	// NoOIDC is set when a kubeconfig fetch found no OIDC on the cluster. The metadata
	// listing does not say, so the index learns it on first use.
	NoOIDC bool `json:"no_oidc,omitempty"`
	// HostUID is the uid of the cluster hosting this one. It is set only on virtual
	// clusters. Host is that cluster's project/cluster ref, empty when the host is not in
	// the same listing.
	HostUID string `json:"host_uid,omitempty"`
	Host    string `json:"host,omitempty"`
}

// Virtual reports whether this is a virtual cluster running on a host cluster.
func (c Cluster) Virtual() bool { return c.HostUID != "" }

// CanAdmin reports whether the caller may download this cluster's admin kubeconfig.
func (c Cluster) CanAdmin() bool {
	for _, p := range c.Permissions {
		if p == AdminPermission {
			return true
		}
	}
	return false
}

// Ref is the unambiguous project/cluster form.
func (c Cluster) Ref() string { return c.Project + "/" + c.Name }

// Index is the cached listing.
type Index struct {
	UpdatedAt time.Time `json:"updated_at"`
	Clusters  []Cluster `json:"clusters"`
	// SkippedProjects are projects that refused to list their clusters. When there are any,
	// a cluster missing from the index is not known to be gone.
	SkippedProjects []string `json:"skipped_projects,omitempty"`
	// ListedByProject is how many projects were listed one at a time because Palette
	// refused the tenant-wide listing. Zero means the tenant-wide listing was used.
	ListedByProject int `json:"listed_by_project,omitempty"`
}

// Complete reports whether every project the user can reach was listed, so that a cluster
// missing from the index no longer exists for this user.
func (i *Index) Complete() bool { return len(i.SkippedProjects) == 0 }

// Source is the part of the Palette client the index needs.
type Source interface {
	Metadata(ctx context.Context) ([]palette.ClusterMeta, error)
	Projects(ctx context.Context) ([]palette.Project, error)
}

// ProjectSource is what a Source also offers when it can list clusters one project at a
// time. Build uses it for a user Palette refuses the tenant-wide listing.
type ProjectSource interface {
	Me(ctx context.Context) (palette.Me, error)
	ProjectMetadata(ctx context.Context, projectUID string) ([]palette.ClusterMeta, error)
}

// ProjectLister is what a ProjectSource may also offer: the plain cluster listing of one
// project. byProject tries it when the dashboard listing refuses a project.
type ProjectLister interface {
	ProjectClusters(ctx context.Context, projectUID string) ([]palette.ClusterMeta, error)
}

// projectFetches is how many per-project listings run at once.
const projectFetches = 8

// byProject lists the clusters of every project the user holds a permission in. A project
// that answers 403 is left out: a permission there need not include listing clusters. Any
// other failure is an error, so the index is never silently short.
func byProject(ctx context.Context, src ProjectSource) (metas []palette.ClusterMeta, skipped []string, listed int, err error) {
	me, err := src.Me(ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(me.ProjectUIDs) == 0 {
		return nil, nil, 0, errors.New("this user holds no project permissions")
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		out  []palette.ClusterMeta
		ferr error
		ok   int
		sem  = make(chan struct{}, projectFetches)
	)
	for _, uid := range me.ProjectUIDs {
		wg.Add(1)
		go func(uid string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			metas, err := src.ProjectMetadata(ctx, uid)
			if errors.Is(err, palette.ErrForbidden) {
				// The dashboard call refuses some resource-role users that the plain list
				// accepts (seen 12/14/26: HTTP 500 ResourceAccessDenied from the dashboard
				// call while GET /v1/spectroclusters answered 200). Try the plain list
				// before leaving the project out. Not used for the tenant-wide listing.
				if pl, ok := src.(ProjectLister); ok {
					metas, err = pl.ProjectClusters(ctx, uid)
					if errors.Is(err, palette.ErrNotFound) {
						// No plain listing to offer: the dashboard refusal stands.
						err = palette.ErrForbidden
					}
				}
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, palette.ErrForbidden):
				skipped = append(skipped, uid)
			case err != nil:
				if ferr == nil {
					ferr = err
				}
			default:
				ok++
				for _, m := range metas {
					if m.Annotations["projectUid"] == "" {
						// Asked for by project, so the project is known either way.
						ann := map[string]string{}
						for k, v := range m.Annotations {
							ann[k] = v
						}
						ann["projectUid"] = uid
						m.Annotations = ann
					}
					out = append(out, m)
				}
			}
		}(uid)
	}
	wg.Wait()
	if ferr != nil {
		return nil, nil, 0, ferr
	}
	if ok == 0 {
		return nil, nil, 0, fmt.Errorf("none of this user's %d projects allows listing clusters: %w", len(me.ProjectUIDs), palette.ErrForbidden)
	}
	// Projects answer in any order, and a cluster must appear once.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].UID < out[j].UID
	})
	seen := map[string]bool{}
	uniq := out[:0]
	for _, m := range out {
		if !seen[m.UID] {
			seen[m.UID] = true
			uniq = append(uniq, m)
		}
	}
	sort.Strings(skipped)
	return uniq, skipped, ok, nil
}

// ErrNoIndex means no index file exists yet.
var ErrNoIndex = errors.New("no cluster index yet")

// Build fetches clusters and projects concurrently and assembles the index. A failed
// projects call is not fatal: clusters then show their project uid as the name. When
// Palette refuses the tenant-wide cluster listing with a 403, the clusters are listed one
// project at a time instead.
func Build(ctx context.Context, src Source, now time.Time) (*Index, error) {
	var (
		wg       sync.WaitGroup
		metas    []palette.ClusterMeta
		projects []palette.Project
		merr     error
		perr     error
		skipped  []string
		listed   int
	)
	wg.Add(2)
	go func() { defer wg.Done(); metas, merr = src.Metadata(ctx) }()
	go func() { defer wg.Done(); projects, perr = src.Projects(ctx) }()
	wg.Wait()
	if ps, ok := src.(ProjectSource); ok && errors.Is(merr, palette.ErrForbidden) {
		// A user with project-level access only: ask project by project.
		if metas, skipped, listed, merr = byProject(ctx, ps); merr != nil {
			return nil, fmt.Errorf("fetch cluster index by project: %w", merr)
		}
	}
	if merr != nil {
		return nil, fmt.Errorf("fetch cluster index: %w", merr)
	}
	names := map[string]string{}
	if perr == nil {
		for _, p := range projects {
			names[p.UID] = printable(p.Name)
		}
	}
	idx := &Index{UpdatedAt: now.UTC(), SkippedProjects: skipped, ListedByProject: listed}
	for _, m := range metas {
		if deleted(m) {
			continue
		}
		puid := m.Annotations["projectUid"]
		proj := names[puid]
		switch {
		case proj != "":
		case puid != "":
			proj = puid
		default:
			proj = "tenant"
		}
		var perms []string
		for _, p := range strings.Split(m.Annotations["permissions"], ",") {
			if p = strings.TrimSpace(p); p != "" {
				perms = append(perms, p)
			}
		}
		idx.Clusters = append(idx.Clusters, Cluster{Name: printable(m.Name), UID: m.UID, ProjectUID: puid, Project: proj, Permissions: perms, HostUID: m.HostUID()})
	}
	refs := make(map[string]string, len(idx.Clusters))
	for _, c := range idx.Clusters {
		refs[c.UID] = c.Ref()
	}
	for n := range idx.Clusters {
		if h := idx.Clusters[n].HostUID; h != "" {
			idx.Clusters[n].Host = refs[h]
		}
	}
	sort.Slice(idx.Clusters, func(i, j int) bool { return idx.Clusters[i].Ref() < idx.Clusters[j].Ref() })
	return idx, nil
}

// printable replaces control and invisible formatting characters. Names are shown in the
// picker and in messages, where an escape sequence would reach the terminal, and completion
// prints one name per line. Calls to Palette use the uid, so the real name is not needed.
// The code point stays readable, and two different names never become the same one: files and
// contexts are kept by name, so that would point one cluster's context at the other.
func printable(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == unicode.ReplacementChar || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			fmt.Fprintf(&b, "%c%06X", unicode.ReplacementChar, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// legacyName is printable for a name that may have gone through it already. A name that still
// has a character printable replaces has not.
func legacyName(name string) string {
	if strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) < 0 {
		return name
	}
	return printable(name)
}

func deleted(m palette.ClusterMeta) bool {
	if strings.EqualFold(m.Annotations["deleted"], "true") {
		return true
	}
	// Palette sends the zero time for live objects.
	return m.Deletion != "" && !strings.HasPrefix(m.Deletion, "0001-")
}

// CarryOver copies what the index learned on first use from an older index, matched by
// cluster uid, because a rebuild from the metadata listing cannot know it.
func (i *Index) CarryOver(prev *Index) {
	if prev == nil {
		return
	}
	no := make(map[string]bool, len(prev.Clusters))
	for _, c := range prev.Clusters {
		if c.NoOIDC {
			no[c.UID] = true
		}
	}
	for n := range i.Clusters {
		i.Clusters[n].NoOIDC = no[i.Clusters[n].UID]
	}
}

// SetNoOIDC records whether a cluster has OIDC and reports whether the entry changed.
func (i *Index) SetNoOIDC(uid string, no bool) bool {
	for n := range i.Clusters {
		if i.Clusters[n].UID == uid && i.Clusters[n].NoOIDC != no {
			i.Clusters[n].NoOIDC = no
			return true
		}
	}
	return false
}

// Filter returns a copy holding only the clusters keep accepts. UpdatedAt is kept.
func (i *Index) Filter(keep func(Cluster) bool) *Index {
	out := &Index{UpdatedAt: i.UpdatedAt}
	for _, c := range i.Clusters {
		if keep(c) {
			out.Clusters = append(out.Clusters, c)
		}
	}
	return out
}

// HostedBy resolves q like Resolve and returns the virtual clusters it hosts. A cluster
// that hosts none gives an empty index. A q that resolves to nothing is an error.
func (i *Index) HostedBy(q string) (*Index, error) {
	host, err := i.Resolve(q)
	if err != nil {
		return nil, err
	}
	return i.Filter(func(c Cluster) bool { return c.HostUID == host.UID }), nil
}

// Stale reports whether the index is older than StaleAfter.
func (i *Index) Stale(now time.Time) bool { return now.Sub(i.UpdatedAt) > StaleAfter }

// Load reads the index file.
func Load(path string) (*Index, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoIndex
	}
	if err != nil {
		return nil, fmt.Errorf("read index: %w", err)
	}
	var i Index
	if err := json.Unmarshal(b, &i); err != nil {
		return nil, fmt.Errorf("parse index %s: %w", path, err)
	}
	// An index from a release before printable holds names as Palette sent them.
	for n := range i.Clusters {
		c := &i.Clusters[n]
		c.Name, c.Project, c.Host = legacyName(c.Name), legacyName(c.Project), legacyName(c.Host)
	}
	return &i, nil
}

// Save writes the index atomically.
func (i *Index) Save(path string) error {
	b, err := json.Marshal(i)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(path, b)
}

// ErrNotFound means a name matched no cluster.
var ErrNotFound = errors.New("no such cluster")

// AmbiguousError lists the candidates for a name that matched several clusters.
type AmbiguousError struct {
	Query      string
	Candidates []string
}

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("%q is ambiguous, use project/cluster: %s", e.Query, strings.Join(e.Candidates, ", "))
}

// Named reports whether q is the cluster's full name or project/cluster form, as shown here or
// as Palette has it.
func (c Cluster) Named(q string) bool {
	p := printable(q)
	return c.Name == q || c.Name == p || c.Ref() == q || c.Ref() == p
}

// Resolve finds a cluster by name. Order: exact project/cluster, exact name, unique name
// prefix. Several matches at one step are an error naming project/cluster forms.
//
// q can be a name as shown here or as Palette has it. The two differ only for a name with a
// character printable replaces. One cluster can be shown the way another one is really named,
// so both readings are matched at each step, and a q that fits two clusters picks neither.
func (i *Index) Resolve(q string) (Cluster, error) {
	p := printable(q)
	steps := []func(Cluster) bool{
		func(c Cluster) bool { return c.Ref() == q || c.Ref() == p },
		func(c Cluster) bool { return c.Name == q || c.Name == p },
		func(c Cluster) bool {
			return strings.HasPrefix(c.Name, q) || strings.HasPrefix(c.Ref(), q) ||
				strings.HasPrefix(c.Name, p) || strings.HasPrefix(c.Ref(), p)
		},
	}
	for _, match := range steps {
		var hits []Cluster
		for _, c := range i.Clusters {
			if match(c) {
				hits = append(hits, c)
			}
		}
		switch len(hits) {
		case 0:
			continue
		case 1:
			return hits[0], nil
		}
		amb := &AmbiguousError{Query: q}
		for _, h := range hits {
			amb.Candidates = append(amb.Candidates, h.Ref())
		}
		return Cluster{}, amb
	}
	return Cluster{}, fmt.Errorf("%w: %q", ErrNotFound, q)
}
