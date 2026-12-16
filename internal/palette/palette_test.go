package palette

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestClientCalls(t *testing.T) {
	var gotAuth, gotProject, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotProject = r.Header.Get("Authorization"), r.Header.Get("ProjectUid")
		b := make([]byte, 16)
		n, _ := r.Body.Read(b)
		gotBody = string(b[:n])
		switch r.URL.Path {
		case "/v1/dashboard/spectroclusters/metadata":
			w.Write([]byte(`{"items":[{"name":"a","uid":"u","annotations":{"projectUid":"p","permissions":"x,y"},"deletionTimestamp":"0001-01-01T00:00:00.000Z"}]}`))
		case "/v1/dashboard/projects":
			w.Write([]byte(`{"items":[{"metadata":{"name":"Default","uid":"p"}}]}`))
		case "/v1/spectroclusters/u/assets/kubeconfigclient":
			w.Write([]byte("kc"))
		case "/v1/spectroclusters/nooidc/assets/kubeconfigclient":
			http.NotFound(w, r)
		default:
			http.Error(w, "secret-detail", 500)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/", HTTP: srv.Client(), Token: func() (string, error) { return "RT", nil }}
	ctx := context.Background()

	m, err := c.Metadata(ctx)
	if err != nil || len(m) != 1 || m[0].Annotations["permissions"] != "x,y" || gotAuth != "RT" || gotProject != "" {
		t.Fatalf("metadata %+v %v auth=%q", m, err, gotAuth)
	}
	p, err := c.Projects(ctx)
	if err != nil || p[0].Name != "Default" || gotBody != "{}" {
		t.Fatalf("projects %+v %v body=%q", p, err, gotBody)
	}
	b, err := c.KubeconfigClient(ctx, "u", "p")
	if err != nil || string(b) != "kc" || gotProject != "p" {
		t.Fatalf("kubeconfig %q %v project=%q", b, err, gotProject)
	}
	if _, err := c.KubeconfigClient(ctx, "nooidc", "p"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	_, err = c.AdminKubeconfig(ctx, "u", "p")
	if err == nil || strings.Contains(err.Error(), "secret-detail") {
		t.Fatalf("error must not echo the body: %v", err)
	}
}

func TestRenewOnce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "new" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	renews := 0
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: func() (string, error) { return "old", nil },
		Renew: func(_ context.Context, rejected string) (string, error) {
			renews++
			if rejected != "old" {
				t.Errorf("rejected = %q", rejected)
			}
			return "new", nil
		}}
	if _, err := c.Metadata(context.Background()); err != nil || calls.Load() != 2 || renews != 1 {
		t.Fatalf("err %v calls %d renews %d", err, calls.Load(), renews)
	}
	// a token that is still rejected after renewing fails instead of looping
	c.Renew = func(context.Context, string) (string, error) { return "still-bad", nil }
	calls.Store(0)
	if _, err := c.Metadata(context.Background()); err == nil || !strings.Contains(err.Error(), "kubectl palette login") || calls.Load() != 2 {
		t.Fatalf("err %v calls %d", err, calls.Load())
	}
}

func TestMetadataHostClusterAnnotation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"name":"v","uid":"v1","annotations":{"hostClusterUid":"h1"}},{"name":"h","uid":"h1","annotations":{}},{"name":"n","uid":"n1"}]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: func() (string, error) { return "RT", nil }}
	m, err := c.Metadata(context.Background())
	if err != nil || len(m) != 3 {
		t.Fatalf("%+v %v", m, err)
	}
	if m[0].HostUID() != "h1" || m[1].HostUID() != "" || m[2].HostUID() != "" {
		t.Fatalf("%+v", m)
	}
}

func TestErrorCodeMapsToForbidden(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		forbidden bool
		wantText  string
	}{
		{"500 ResourceAccessDenied", 500, `{"code":"ResourceAccessDenied","message":"Project 'SECRET-NAME' access denied"}`, true, "HTTP 500 ResourceAccessDenied"},
		{"500 OperationForbidden", 500, `{"code":"OperationForbidden","message":"Operation 'cluster.get' is forbidden SECRET-NAME"}`, true, "HTTP 500 OperationForbidden"},
		{"500 AccessDenied", 500, `{"code":"AccessDenied","message":"SECRET-NAME"}`, true, "HTTP 500 AccessDenied"},
		{"400 AccessDenied", 400, `{"code":"AccessDenied","message":"SECRET-NAME"}`, true, "HTTP 400 AccessDenied"},
		{"500 other code", 500, `{"code":"InternalError","message":"SECRET-NAME"}`, false, "HTTP 500"},
		{"500 no code", 500, `{"message":"SECRET-NAME"}`, false, "HTTP 500"},
		{"500 non-JSON", 500, `SECRET-NAME ResourceAccessDenied`, false, "HTTP 500"},
		{"500 empty", 500, ``, false, "HTTP 500"},
		{"403 plain", 403, `SECRET-NAME`, true, "HTTP 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: func() (string, error) { return "t", nil }}
			_, err := c.ProjectMetadata(context.Background(), "p")
			if err == nil {
				t.Fatal("want an error")
			}
			if errors.Is(err, ErrForbidden) != tc.forbidden {
				t.Errorf("Is ErrForbidden = %v, want %v (%v)", !tc.forbidden, tc.forbidden, err)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("err = %q, want it to hold %q", err, tc.wantText)
			}
			if strings.Contains(err.Error(), "SECRET-NAME") || strings.Contains(err.Error(), "message") {
				t.Errorf("error echoes the body: %q", err)
			}
		})
	}
}

func TestProjectClustersPages(t *testing.T) {
	var queries []string
	var projects []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/spectroclusters" {
			http.NotFound(w, r)
			return
		}
		queries = append(queries, r.URL.RawQuery)
		projects = append(projects, r.Header.Get("ProjectUid"))
		switch r.URL.Query().Get("continue") {
		case "":
			w.Write([]byte(`{"items":[{"metadata":{"name":"a","uid":"u1","annotations":{"permissions":"x"},"deletionTimestamp":"0001-01-01T00:00:00Z"}}],"listmeta":{"continue":"tok 1"}}`))
		case "tok 1":
			w.Write([]byte(`{"items":[{"metadata":{"name":"b","uid":"u2"}}],"listmeta":{}}`))
		default:
			http.Error(w, "bad", 500)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: func() (string, error) { return "t", nil }}
	got, err := c.ProjectClusters(context.Background(), "p1")
	if err != nil || len(got) != 2 || got[0].Name != "a" || got[1].UID != "u2" || got[0].Annotations["permissions"] != "x" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if len(queries) != 2 || queries[0] != "limit=100" || queries[1] != "limit=100&continue=tok+1" {
		t.Errorf("queries = %v", queries)
	}
	if projects[0] != "p1" || projects[1] != "p1" {
		t.Errorf("project headers = %v", projects)
	}
}

// A page token that comes back again means the listing never ended: an error, never a
// partial list. Covers the same token at once and a cycle across two tokens.
func TestProjectClustersRepeatedToken(t *testing.T) {
	for name, pages := range map[string]map[string]string{
		"same token": {"": "t1", "t1": "t1"},
		"cycle":      {"": "t1", "t1": "t2", "t2": "t1"},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls > 10 {
					http.Error(w, "loop", 500)
					return
				}
				next := pages[r.URL.Query().Get("continue")]
				fmt.Fprintf(w, `{"items":[{"metadata":{"name":"c%d","uid":"u%d"}}],"listmeta":{"continue":%q}}`, calls, calls, next)
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: func() (string, error) { return "t", nil }}
			got, err := c.ProjectClusters(context.Background(), "p1")
			if err == nil || got != nil || !strings.Contains(err.Error(), "repeated a page token") {
				t.Fatalf("got %+v, %v", got, err)
			}
			if calls > len(pages) {
				t.Errorf("%d requests for %d pages", calls, len(pages))
			}
		})
	}
}
