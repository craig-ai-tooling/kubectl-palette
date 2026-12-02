package shell

import (
	"os"
	"os/exec"
	"testing"
)

func TestAddKubeconfig(t *testing.T) {
	dir := t.TempDir()
	ctx, adm := dir+"/it's ctx", dir+"/it's admin"
	for _, sh := range []string{"bash", "zsh"} {
		bin, err := exec.LookPath(sh)
		if err != nil {
			t.Logf("no %s", sh)
			continue
		}
		for _, tc := range []struct {
			name, kc, want string
			exists         bool
		}{
			{"no file", "", "", false},
			{"no file, own list", "/a", "/a", false},
			{"no list", "", ctx + ":" + adm, true},
			{"own list", "/a:/b", "/a:/b:" + adm, true},
			{"already listed", "/a:" + adm, "/a:" + adm, true},
		} {
			t.Run(sh+" "+tc.name, func(t *testing.T) {
				os.Remove(adm)
				if tc.exists {
					if err := os.WriteFile(adm, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.Command(bin, "-c", AddKubeconfig(ctx, adm)+`printf %s "${KUBECONFIG-}"`)
				cmd.Env = []string{"PATH=/usr/bin:/bin"}
				if tc.kc != "" {
					cmd.Env = append(cmd.Env, "KUBECONFIG="+tc.kc)
				}
				out, err := cmd.CombinedOutput()
				if err != nil || string(out) != tc.want {
					t.Fatalf("%v %q, want %q", err, out, tc.want)
				}
			})
		}
	}
}
