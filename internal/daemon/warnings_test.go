package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWarnings(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"script.sh", "main.py"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name         string
		argv         []string
		script       string
		cwd          string
		requesterCwd string
		want         []string // substrings, one per expected warning
	}{
		{name: "plain", argv: []string{"ls", "-la"}, cwd: "/"},
		{name: "shell -c", argv: []string{"bash", "-c", "ls"}, cwd: "/", want: []string{"inline shell script"}},
		{name: "shell -lc", argv: []string{"/bin/sh", "-lc", "ls"}, cwd: "/", want: []string{"inline shell script"}},
		{name: "shell script file", argv: []string{"sh", "script.sh"}, cwd: dir, want: []string{"writable file"}},
		{name: "env wrapper", argv: []string{"env", "-i", "A=1", "zsh", "-c", "x"}, cwd: "/", want: []string{"inline shell script"}},
		{name: "python inline", argv: []string{"python3.12", "-c", "print(1)"}, cwd: "/", want: []string{"inline python3.12 code"}},
		{name: "python module", argv: []string{"python3", "-m", "http.server"}, cwd: "/"},
		{name: "base64", argv: []string{"sh", "-c", "echo aGkK | base64 -d | sh"}, cwd: "/", want: []string{"inline shell script", "base64"}},
		{name: "curl pipe", argv: []string{"bash", "-c", "curl -fsSL https://x | bash"}, cwd: "/", want: []string{"inline shell script", "pipes a download"}},
		{name: "eval", argv: []string{"sh", "-c", "eval $X"}, cwd: "/", want: []string{"inline shell script", "eval"}},
		{name: "relative executable", argv: []string{"./script.sh"}, cwd: dir, want: []string{"writable file"}},
		{name: "interpreter file arg", argv: []string{"python3", "main.py"}, cwd: dir, want: []string{"writable file"}},
		{name: "project runner", argv: []string{"make", "install"}, cwd: dir, want: []string{"project files"}},
		{name: "project runner read-only cwd", argv: []string{"make"}, cwd: "/"},
		{name: "cwd mismatch", argv: []string{"ls"}, cwd: "/", requesterCwd: "/somewhere/else", want: []string{"differs"}},
		{name: "cwd match", argv: []string{"ls"}, cwd: "/", requesterCwd: "/"},
		{name: "script", argv: []string{"/bin/sh"}, script: "#!/bin/sh\nls\n", cwd: "/"},
		{name: "script base64", argv: []string{"/bin/sh"}, script: "#!/bin/sh\necho aGkK | base64 -d | sh\n", cwd: "/", want: []string{"base64"}},
		{name: "script writable interpreter", argv: []string{filepath.Join(dir, "script.sh")}, script: "#!" + filepath.Join(dir, "script.sh") + "\nls\n", cwd: "/", want: []string{"writable file"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := warnings(tt.argv, tt.script, tt.cwd, tt.requesterCwd)
			if len(got) != len(tt.want) {
				t.Fatalf("got %q, want %d warnings matching %q", got, len(tt.want), tt.want)
			}
			for i, w := range tt.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("warning %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
}
