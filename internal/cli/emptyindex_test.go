package cli

import (
	"strings"
	"testing"
	"time"
)

const checkHint = "Check the user's roles and resource filters in Palette."

// An index with no clusters says on stderr what Palette answered, on sync and on login.
func TestSyncExplainsAnEmptyIndex(t *testing.T) {
	plain := `{"name":"menu-dev","uid":"um","annotations":{"projectUid":"p1","permissions":"cluster.get"}}`
	for _, tc := range []struct {
		name      string
		clusters  string            // tenant-wide listing, when byProject is nil
		byProject map[string]string // project access only
		want      string            // wanted on stderr; empty means no note
	}{
		{"tenant-wide listing is empty", "[]", nil,
			"Palette listed no clusters for this user (tenant-wide listing). " + checkHint},
		{"one project listed, none found", "", map[string]string{"p1": "[]"},
			"Palette listed no clusters for this user in 1 project (listed project by project). " + checkHint},
		{"two projects listed, none found", "", map[string]string{"p1": "[]", "p2": "[]"},
			"Palette listed no clusters for this user in 2 projects (listed project by project). " + checkHint},
		{"one listed, one refused", "", map[string]string{"p1": "[]", "p2": "403"},
			"Palette listed no clusters for this user in 1 project (listed project by project), and refused the listing in 1 other project. " + checkHint},
		{"clusters found by project", "", map[string]string{"p1": "[" + plain + "]"}, ""},
		{"clusters found tenant-wide", "", nil, ""},
	} {
		for _, cmd := range []string{"sync", "login"} {
			t.Run(tc.name+"/"+cmd, func(t *testing.T) {
				h := ctxHarness(t)
				if tc.byProject != nil {
					h.f.mu.Lock()
					h.f.byProject = tc.byProject
					h.f.mu.Unlock()
				} else if tc.clusters != "" {
					h.setClusters(tc.clusters)
				}
				args := []string{"sync"}
				if cmd == "login" {
					h.loginSeam()
					args = []string{"login", "--no-browser"}
				}
				code, out, errs := h.run(args...)
				if code != 0 {
					t.Fatalf("code %d: %s", code, errs)
				}
				if tc.want == "" {
					if strings.Contains(errs, "Palette listed no clusters") {
						t.Fatalf("note on a non-empty index: %q", errs)
					}
					return
				}
				if !strings.Contains(errs, tc.want+"\n") {
					t.Fatalf("stderr = %q, want it to hold %q", errs, tc.want)
				}
				if cmd == "sync" && !strings.HasPrefix(out, "indexed 0 clusters") {
					t.Fatalf("stdout = %q", out)
				}
			})
		}
	}
}

// With no clusters in the index, use says so and what to run, with or without a name.
func TestUseWithAnEmptyIndex(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"no name", []string{"use", "--print-env"},
			[]string{"has no clusters", "kubectl palette sync --tenant "}},
		{"no name, numbered list", []string{"use", "--no-fuzzy", "--print-env"},
			[]string{"has no clusters", "kubectl palette sync --tenant "}},
		{"a name", []string{"use", "menu-dev", "--print-env"},
			[]string{`no such cluster: "menu-dev"`, "has no clusters", "kubectl palette sync --tenant "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, time.Now().Add(time.Hour))
			h.setClusters("[]")
			h.f.mu.Lock()
			h.f.byProject = map[string]string{"p1": "[]"}
			h.f.mu.Unlock()
			if code, _, e := h.run("sync"); code != 0 {
				t.Fatal(e)
			}
			code, out, e := h.run(tc.args...)
			if code == 0 || out != "" {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out, e)
			}
			for _, w := range tc.want {
				if !strings.Contains(e, w) {
					t.Errorf("stderr = %q, want it to hold %q", e, w)
				}
			}
		})
	}
}

// A name missing from an index that has clusters keeps the plain message.
func TestUseNotFoundWithClustersKeepsPlainMessage(t *testing.T) {
	h := newHarness(t, time.Now().Add(time.Hour))
	if code, _, e := h.run("sync"); code != 0 {
		t.Fatal(e)
	}
	code, _, e := h.run("use", "nosuch", "--print-env")
	if code == 0 || !strings.Contains(e, `no such cluster: "nosuch"`) || strings.Contains(e, "has no clusters") {
		t.Fatalf("code %d: %s", code, e)
	}
}
