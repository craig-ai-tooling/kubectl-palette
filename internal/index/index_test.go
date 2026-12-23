package index

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/craig-ai-tooling/kubectl-palette/internal/palette"
)

type fakeSrc struct {
	metas    []palette.ClusterMeta
	projects []palette.Project
	perr     error
}

func (f fakeSrc) Metadata(context.Context) ([]palette.ClusterMeta, error) { return f.metas, nil }
func (f fakeSrc) Projects(context.Context) ([]palette.Project, error)     { return f.projects, f.perr }

func meta(name, uid, proj, perms string, ann map[string]string, del string) palette.ClusterMeta {
	a := map[string]string{"projectUid": proj, "permissions": perms}
	for k, v := range ann {
		a[k] = v
	}
	return palette.ClusterMeta{Name: name, UID: uid, Annotations: a, Deletion: del}
}

func sample() *Index {
	src := fakeSrc{
		metas: []palette.ClusterMeta{
			meta("alpha", "u1", "p1", "cluster.get,"+AdminPermission, nil, "0001-01-01T00:00:00.000Z"),
			meta("alpine", "u2", "p2", "cluster.get", nil, ""),
			meta("dup", "u3", "p1", "", nil, ""),
			meta("dup", "u4", "p2", "", nil, ""),
			meta("gone", "u5", "p1", "", map[string]string{"deleted": "true"}, ""),
			meta("gone2", "u6", "p1", "", nil, "2026-11-01T00:00:00Z"),
			meta("orphan", "u7", "", "", nil, ""),
		},
		projects: []palette.Project{{UID: "p1", Name: "Default"}, {UID: "p2", Name: "Dev"}},
	}
	i, _ := Build(context.Background(), src, time.Now())
	return i
}

func TestBuildFiltersDeletedAndMapsProjects(t *testing.T) {
	i := sample()
	if len(i.Clusters) != 5 {
		t.Fatalf("got %d clusters: %+v", len(i.Clusters), i.Clusters)
	}
	var alpha, orphan Cluster
	for _, c := range i.Clusters {
		switch c.Name {
		case "gone", "gone2":
			t.Errorf("deleted cluster %s kept", c.Name)
		case "alpha":
			alpha = c
		case "orphan":
			orphan = c
		}
	}
	if alpha.Project != "Default" || !alpha.CanAdmin() {
		t.Errorf("alpha: %+v", alpha)
	}
	if orphan.Project != "tenant" {
		t.Errorf("orphan project = %q", orphan.Project)
	}
	if i.Clusters[1].CanAdmin() {
		t.Errorf("admin permission leaked to %+v", i.Clusters[1])
	}
}

// Names are printed in the picker, in messages and one per line for completion. A control or
// formatting character in one must not reach the terminal or start a new line.
func TestBuildReplacesControlCharactersInNames(t *testing.T) {
	i, err := Build(context.Background(), fakeSrc{
		metas:    []palette.ClusterMeta{meta("a\x1b[2J\nb\u202ec", "u1", "p1", "", nil, ""), meta("Größe 1", "u2", "p2", "", nil, "")},
		projects: []palette.Project{{UID: "p1", Name: "x\ry"}, {UID: "p2", Name: "My Project"}},
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range i.Clusters {
		got[c.UID] = c.Ref()
	}
	want := map[string]string{"u1": "x\ufffd00000Dy/a\ufffd00001B[2J\ufffd00000Ab\ufffd00202Ec", "u2": "My Project/Größe 1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Files and contexts are kept by name, so two clusters whose names differ only in a replaced
// character must stay two, and each is still found by the name Palette has for it.
func TestReplacedCharactersKeepNamesApart(t *testing.T) {
	names := []string{"web\u200d", "web\u200c", "web\ufffd", "web\ufffd00200D", "web"}
	var metas []palette.ClusterMeta
	for _, n := range names {
		metas = append(metas, meta(n, n, "p1", "", nil, ""))
	}
	i, err := Build(context.Background(), fakeSrc{metas: metas, projects: []palette.Project{{UID: "p1", Name: "p"}}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]string{}
	for _, c := range i.Clusters {
		if other, dup := refs[c.Ref()]; dup {
			t.Fatalf("%q and %q are both shown as %q", other, c.UID, c.Ref())
		}
		refs[c.Ref()] = c.UID
		if c.UID == "web\u200d" {
			continue // shown the way Palette names another cluster, see below
		}
		if got, err := i.Resolve(c.Ref()); err != nil || got.UID != c.UID {
			t.Fatalf("shown name %q resolved to %q, %v", c.Ref(), got.UID, err)
		}
	}
	for _, n := range []string{"web\u200d", "web\u200c", "web\ufffd", "web"} {
		got, err := i.Resolve(n)
		if err != nil || got.UID != n {
			t.Fatalf("Palette's name %q resolved to %q, %v", n, got.UID, err)
		}
		if !got.Named(n) {
			t.Fatalf("%q is not taken as a full name of its cluster", n)
		}
	}
	// "web\ufffd00200D" is one cluster's name in Palette and what another one is shown as. A
	// command must not guess.
	for _, q := range []string{"web\ufffd00200D", "p/web\ufffd00200D"} {
		var amb *AmbiguousError
		if got, err := i.Resolve(q); !errors.As(err, &amb) || len(amb.Candidates) != 2 {
			t.Fatalf("%q resolved to %q, %v: want both clusters named", q, got.UID, err)
		}
	}
}

// An index file from before names were made printable can hold an escape sequence. It must not
// reach the terminal until the next sync replaces the file, and a name that is printable
// already stays as it is.
func TestLoadMakesOldNamesPrintable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "index.json")
	old := &Index{Clusters: []Cluster{
		{Name: "a\x1b[2J", Project: "p\x07", Host: "p\x07/h", UID: "u1"},
		{Name: "web\ufffd00200D", Project: "p", UID: "u2"},
	}}
	if err := old.Save(p); err != nil {
		t.Fatal(err)
	}
	i, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c := i.Clusters[0]; c.Name != "a\ufffd00001B[2J" || c.Project != "p\ufffd000007" || c.Host != "p\ufffd000007/h" {
		t.Fatalf("got %q %q %q", c.Name, c.Project, c.Host)
	}
	if c := i.Clusters[1]; c.Name != "web\ufffd00200D" {
		t.Fatalf("a printable name changed to %q", c.Name)
	}
}

func TestBuildProjectsFailureFallsBackToUID(t *testing.T) {
	i, err := Build(context.Background(), fakeSrc{
		metas: []palette.ClusterMeta{meta("a", "u", "p1", "", nil, "")}, perr: errors.New("boom"),
	}, time.Now())
	if err != nil || i.Clusters[0].Project != "p1" {
		t.Fatalf("%+v %v", i, err)
	}
}

func TestResolve(t *testing.T) {
	i := sample()
	for _, tc := range []struct {
		name, q, want string // want is a ref, "ambiguous" or "missing"
	}{
		{"exact", "alpha", "Default/alpha"},
		{"unique prefix", "alp", "ambiguous"},
		{"longer prefix", "alph", "Default/alpha"},
		{"exact beats prefix", "alpine", "Dev/alpine"},
		{"collision", "dup", "ambiguous"},
		{"project/cluster", "Dev/dup", "Dev/dup"},
		{"missing", "zzz", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := i.Resolve(tc.q)
			var amb *AmbiguousError
			switch tc.want {
			case "ambiguous":
				if !errors.As(err, &amb) {
					t.Fatalf("err = %v", err)
				}
			case "missing":
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("err = %v", err)
				}
			default:
				if err != nil || c.Ref() != tc.want {
					t.Fatalf("got %v err %v", c.Ref(), err)
				}
			}
		})
	}
}

func TestSaveLoadStale(t *testing.T) {
	p := filepath.Join(t.TempDir(), "i.json")
	if _, err := Load(p); !errors.Is(err, ErrNoIndex) {
		t.Fatalf("err = %v", err)
	}
	i := sample()
	if err := i.Save(p); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil || len(got.Clusters) != 5 {
		t.Fatal(err)
	}
	if got.Stale(time.Now()) || !got.Stale(time.Now().Add(11*time.Minute)) {
		t.Fatal("stale threshold wrong")
	}
}

func virtualSample() *Index {
	src := fakeSrc{
		metas: []palette.ClusterMeta{
			meta("host", "h1", "p1", "", nil, ""),
			meta("v1", "v1", "p1", "", map[string]string{"hostClusterUid": "h1"}, ""),
			meta("v2", "v2", "p2", "", map[string]string{"hostClusterUid": "h1"}, ""),
			meta("lost", "v3", "p1", "", map[string]string{"hostClusterUid": "missing"}, ""),
			meta("plain", "c1", "p1", "", nil, ""),
		},
		projects: []palette.Project{{UID: "p1", Name: "Default"}, {UID: "p2", Name: "Dev"}},
	}
	i, _ := Build(context.Background(), src, time.Now())
	return i
}

func TestBuildMarksVirtualClusters(t *testing.T) {
	i := virtualSample()
	got := map[string]Cluster{}
	for _, c := range i.Clusters {
		got[c.Name] = c
	}
	for _, n := range []string{"v1", "v2"} {
		if !got[n].Virtual() || got[n].HostUID != "h1" || got[n].Host != "Default/host" {
			t.Errorf("%s: %+v", n, got[n])
		}
	}
	if !got["lost"].Virtual() || got["lost"].HostUID != "missing" || got["lost"].Host != "" {
		t.Errorf("lost: %+v", got["lost"])
	}
	for _, n := range []string{"host", "plain"} {
		if got[n].Virtual() || got[n].Host != "" {
			t.Errorf("%s marked virtual: %+v", n, got[n])
		}
	}
}

func TestFilter(t *testing.T) {
	i := virtualSample()
	v := i.Filter(Cluster.Virtual)
	if len(v.Clusters) != 3 || !v.UpdatedAt.Equal(i.UpdatedAt) {
		t.Fatalf("%+v", v)
	}
	if len(i.Clusters) != 5 {
		t.Fatal("original changed")
	}
	if n := i.Filter(func(Cluster) bool { return false }); len(n.Clusters) != 0 {
		t.Fatalf("%+v", n)
	}
}

func TestHostedBy(t *testing.T) {
	i := virtualSample()
	got, err := i.HostedBy("host")
	if err != nil || len(got.Clusters) != 2 || got.Clusters[0].Name != "v1" || got.Clusters[1].Name != "v2" {
		t.Fatalf("hit: %+v %v", got, err)
	}
	got, err = i.HostedBy("Default/plain")
	if err != nil || len(got.Clusters) != 0 {
		t.Fatalf("no virtual clusters: %+v %v", got, err)
	}
	if _, err := i.HostedBy("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown host: %v", err)
	}
}

func TestVirtualFieldsRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "i.json")
	i := virtualSample()
	if err := i.Save(p); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	for n, c := range got.Clusters {
		if !reflect.DeepEqual(c, i.Clusters[n]) {
			t.Fatalf("cluster %d: %+v vs %+v", n, c, i.Clusters[n])
		}
	}
	h, _ := got.HostedBy("host")
	if len(h.Clusters) != 2 {
		t.Fatalf("%+v", h)
	}
}

func TestLoadOldFormatIndex(t *testing.T) {
	p := filepath.Join(t.TempDir(), "old.json")
	old := `{"updated_at":"2026-11-01T00:00:00Z","clusters":[{"name":"a","uid":"u","project_uid":"p","project":"Default","permissions":["x"],"no_oidc":true}]}`
	if err := os.WriteFile(p, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil || len(got.Clusters) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	c := got.Clusters[0]
	if c.Virtual() || c.HostUID != "" || c.Host != "" || !c.NoOIDC {
		t.Fatalf("%+v", c)
	}
	if h, err := got.HostedBy("a"); err != nil || len(h.Clusters) != 0 {
		t.Fatalf("%+v %v", h, err)
	}
}

// A user with project-level access only: Palette answers 403 to the tenant-wide listing.
// The index is then built project by project, through the real client, with the project
// scope header on each call.
func TestBuildListsByProjectWhenTenantListingIsForbidden(t *testing.T) {
	item := func(name, uid, proj string) string {
		return fmt.Sprintf(`{"name":%q,"uid":%q,"annotations":{"projectUid":%q,"permissions":"cluster.get"}}`, name, uid, proj)
	}
	for _, tc := range []struct {
		name     string
		projects map[string]string // project uid -> JSON items; "403" and "500" are statuses
		want     []string          // refs, sorted
		wantErr  string
	}{
		{"two projects", map[string]string{"p1": item("menu-dev", "u1", "p1"), "p2": item("other", "u2", "p2")}, []string{"Dev/other", "Mine/menu-dev"}, ""},
		{"a forbidden project is left out", map[string]string{"p1": item("menu-dev", "u1", "p1"), "p2": "403"}, []string{"Mine/menu-dev"}, ""},
		{"a cluster listed twice appears once", map[string]string{"p1": item("menu-dev", "u1", "p1"), "p2": item("menu-dev", "u1", "p1")}, []string{"Mine/menu-dev"}, ""},
		{"a missing project annotation is filled in", map[string]string{"p1": `{"name":"bare","uid":"u9"}`}, []string{"Mine/bare"}, ""},
		{"a project that lists no clusters", map[string]string{"p1": ""}, nil, ""},
		{"every project forbidden", map[string]string{"p1": "403", "p2": "403"}, nil, "none of this user's 2 projects allows listing clusters"},
		{"a failing project fails the build", map[string]string{"p1": item("menu-dev", "u1", "p1"), "p2": "500"}, nil, "HTTP 500"},
		{"no projects", map[string]string{}, nil, "holds no project permissions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tenantWide atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/users/me":
					perms := []string{}
					for uid := range tc.projects {
						perms = append(perms, fmt.Sprintf("%q:[\"cluster.get\"]", uid))
					}
					fmt.Fprintf(w, `{"status":{"projectPermissions":{%s}}}`, strings.Join(perms, ","))
				case "/v1/dashboard/projects":
					fmt.Fprint(w, `{"items":[{"metadata":{"name":"Mine","uid":"p1"}},{"metadata":{"name":"Dev","uid":"p2"}}]}`)
				case "/v1/dashboard/spectroclusters/metadata":
					body, ok := tc.projects[r.Header.Get("ProjectUid")]
					switch {
					case !ok:
						tenantWide.Add(1)
						w.WriteHeader(http.StatusForbidden)
					case body == "403":
						w.WriteHeader(http.StatusForbidden)
					case body == "500":
						w.WriteHeader(http.StatusInternalServerError)
					default:
						fmt.Fprintf(w, `{"items":[%s]}`, body)
					}
				case "/v1/spectroclusters":
					// The plain list refuses what the dashboard call refused.
					w.WriteHeader(http.StatusForbidden)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cl := &palette.Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: func() (string, error) { return "t", nil }}
			idx, err := Build(context.Background(), cl, time.Now())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to hold %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range idx.Clusters {
				got = append(got, c.Ref())
			}
			sort.Strings(got)
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Errorf("refs = %v, want %v", got, tc.want)
			}
			var skipped []string
			for uid, body := range tc.projects {
				if body == "403" {
					skipped = append(skipped, uid)
				}
			}
			sort.Strings(skipped)
			if !reflect.DeepEqual(idx.SkippedProjects, skipped) || idx.Complete() != (len(skipped) == 0) {
				t.Errorf("skipped = %v, complete = %v, want %v", idx.SkippedProjects, idx.Complete(), skipped)
			}
			if want := len(tc.projects) - len(skipped); idx.ListedByProject != want {
				t.Errorf("ListedByProject = %d, want %d", idx.ListedByProject, want)
			}
			if n := tenantWide.Load(); n != 1 {
				t.Errorf("tenant-wide listings = %d, want 1", n)
			}
		})
	}
}

// A 403 with no way to list by project stays the error it was.
func TestBuildForbiddenWithoutProjectSource(t *testing.T) {
	_, err := Build(context.Background(), forbiddenSrc{}, time.Now())
	if !errors.Is(err, palette.ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
}

type forbiddenSrc struct{}

func (forbiddenSrc) Metadata(context.Context) ([]palette.ClusterMeta, error) {
	return nil, palette.ErrForbidden
}
func (forbiddenSrc) Projects(context.Context) ([]palette.Project, error) { return nil, nil }

// The dashboard listing refuses some resource-role users that the plain cluster list
// accepts (seen 12/14/26, HTTP 500 ResourceAccessDenied). byProject then falls back to
// GET /v1/spectroclusters for that project, through the real client.
func TestBuildFallsBackToPlainListPerProject(t *testing.T) {
	denied := `{"code":"ResourceAccessDenied","message":"Project access denied"}`
	for _, tc := range []struct {
		name      string
		dashboard int // status of the dashboard call for p1
		plain     int // status of the plain list for p1, 200 pages through continue
		want      []string
		skipped   []string
		plainHits int32
	}{
		{"fallback pages through continue", 500, 200, []string{"Dev/other", "Mine/one", "Mine/two"}, nil, 2},
		{"dashboard works, no fallback", 200, 200, []string{"Dev/other", "Mine/dash"}, nil, 0},
		{"both refused, project skipped", 500, 500, []string{"Dev/other"}, []string{"p1"}, 1},
		{"dashboard 403, plain works", 403, 200, []string{"Dev/other", "Mine/one", "Mine/two"}, nil, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var plainHits, tenantWide atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proj := r.Header.Get("ProjectUid")
				switch r.URL.Path {
				case "/v1/users/me":
					fmt.Fprint(w, `{"status":{"projectPermissions":{"p1":["cluster.get"],"p2":["cluster.get"]}}}`)
				case "/v1/dashboard/projects":
					fmt.Fprint(w, `{"items":[{"metadata":{"name":"Mine","uid":"p1"}},{"metadata":{"name":"Dev","uid":"p2"}}]}`)
				case "/v1/dashboard/spectroclusters/metadata":
					switch {
					case proj == "":
						tenantWide.Add(1)
						w.WriteHeader(http.StatusForbidden)
					case proj == "p2":
						fmt.Fprint(w, `{"items":[{"name":"other","uid":"u9"}]}`)
					case tc.dashboard == 200:
						fmt.Fprint(w, `{"items":[{"name":"dash","uid":"u7"}]}`)
					default:
						w.WriteHeader(tc.dashboard)
						if tc.dashboard == 500 {
							fmt.Fprint(w, denied)
						}
					}
				case "/v1/spectroclusters":
					if proj != "p1" {
						t.Errorf("plain list for project %q", proj)
					}
					plainHits.Add(1)
					switch {
					case tc.plain != 200:
						w.WriteHeader(tc.plain)
						fmt.Fprint(w, denied)
					case r.URL.Query().Get("continue") == "":
						fmt.Fprint(w, `{"items":[{"metadata":{"name":"one","uid":"u1"}}],"listmeta":{"continue":"c2"}}`)
					default:
						fmt.Fprint(w, `{"items":[{"metadata":{"name":"two","uid":"u2"}}],"listmeta":{}}`)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cl := &palette.Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: func() (string, error) { return "t", nil }}
			idx, err := Build(context.Background(), cl, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range idx.Clusters {
				got = append(got, c.Ref())
			}
			sort.Strings(got)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("refs = %v, want %v", got, tc.want)
			}
			if !reflect.DeepEqual(idx.SkippedProjects, tc.skipped) {
				t.Errorf("skipped = %v, want %v", idx.SkippedProjects, tc.skipped)
			}
			if n := plainHits.Load(); n != tc.plainHits {
				t.Errorf("plain list calls = %d, want %d", n, tc.plainHits)
			}
			if n := tenantWide.Load(); n != 1 {
				t.Errorf("tenant-wide listings = %d, want 1", n)
			}
		})
	}
}

// A project source without the plain listing keeps today's behaviour: skip on forbidden.
type noListerSrc struct{ forbiddenSrc }

func (noListerSrc) Me(context.Context) (palette.Me, error) {
	return palette.Me{ProjectUIDs: []string{"p1", "p2"}}, nil
}
func (noListerSrc) ProjectMetadata(_ context.Context, uid string) ([]palette.ClusterMeta, error) {
	if uid == "p1" {
		return nil, palette.ErrForbidden
	}
	return []palette.ClusterMeta{{Name: "x", UID: "u1"}}, nil
}

func TestBuildByProjectWithoutLister(t *testing.T) {
	idx, err := Build(context.Background(), noListerSrc{}, time.Now())
	if err != nil || len(idx.Clusters) != 1 || !reflect.DeepEqual(idx.SkippedProjects, []string{"p1"}) {
		t.Fatalf("idx = %+v, err = %v", idx, err)
	}
}
