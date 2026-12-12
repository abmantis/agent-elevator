package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

var shells = set("sh", "bash", "zsh", "dash", "ksh", "mksh", "fish", "busybox")

// inlineFlags maps interpreters (without version suffix) to the flag that runs
// code given as an argument.
var inlineFlags = map[string]rune{
	"python": 'c', "perl": 'e', "ruby": 'e', "node": 'e', "php": 'r', "lua": 'e',
}

var versionSuffix = regexp.MustCompile(`[0-9.]+$`)

// projectRunners run files from the working directory (Makefile, package.json,
// flake.nix, ...), which the agent may be able to change after approval.
var projectRunners = set(
	"make", "just", "npm", "npx", "pnpm", "yarn", "bun", "cargo", "go", "gradle", "mvn",
	"pytest", "tox", "nox", "uv", "poetry", "nix", "devenv", "docker", "podman",
)

var obfuscation = []struct {
	re  *regexp.Regexp
	msg string
}{
	{regexp.MustCompile(`base64`), "decodes base64: the real command may be hidden"},
	{regexp.MustCompile(`\beval\b`), "uses eval"},
	{regexp.MustCompile(`\b(curl|wget)\b[^|]*\|\s*(sh|bash|zsh|python3?)\b`), "pipes a download into an interpreter"},
}

const maxFileWarnings = 5

// warnings flags things the user should look at twice before sharing the code.
// They are heuristics, not a security boundary. script is the script argv
// runs, if any.
func warnings(argv []string, script, cwd, requesterCwd string) []string {
	var ws []string

	args := skipEnv(argv)
	if len(args) > 0 {
		base := filepath.Base(args[0])
		inline := false
		if shells[base] && hasShortFlag(args[1:], 'c') {
			inline = true
			ws = append(ws, "runs an inline shell script: read it carefully")
		}
		if f, ok := inlineFlags[versionSuffix.ReplaceAllString(base, "")]; ok && hasShortFlag(args[1:], f) {
			inline = true
			ws = append(ws, fmt.Sprintf("runs inline %s code: read it carefully", base))
		}
		code := script
		if inline {
			code = strings.Join(args, " ")
		}
		if code != "" {
			for _, o := range obfuscation {
				if o.re.MatchString(code) {
					ws = append(ws, o.msg)
				}
			}
		}

		n := 0
		for i, a := range args {
			path := resolve(a, cwd, i == 0)
			if path == "" || !writableFile(path) {
				continue
			}
			if n == maxFileWarnings {
				ws = append(ws, "uses more writable files")
				break
			}
			ws = append(ws, fmt.Sprintf("uses writable file %s: it can change between approval and execution", quoteArg(path)))
			n++
		}

		if projectRunners[base] && writable(cwd) {
			ws = append(ws, fmt.Sprintf("%s may run project files from cwd: they can change between approval and execution", base))
		}
	}

	if requesterCwd != "" {
		if resolved, err := filepath.EvalSymlinks(cwd); err == nil && resolved != requesterCwd {
			ws = append(ws, fmt.Sprintf("cwd differs from the requester's working directory (%s)", quoteArg(requesterCwd)))
		}
	}
	return ws
}

// skipEnv drops a leading `env [options] [NAME=VALUE...]`.
func skipEnv(argv []string) []string {
	if len(argv) == 0 || filepath.Base(argv[0]) != "env" {
		return argv
	}
	i := 1
	for i < len(argv) && (strings.HasPrefix(argv[i], "-") || strings.Contains(argv[i], "=")) {
		i++
	}
	return argv[i:]
}

// hasShortFlag reports whether a short option cluster before "--" contains c
// (e.g. "-c", "-lc").
func hasShortFlag(args []string, c rune) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], c) {
			return true
		}
	}
	return false
}

func resolve(arg, cwd string, isCmd bool) string {
	if isCmd && !strings.Contains(arg, "/") {
		p, err := exec.LookPath(arg)
		if err != nil {
			return ""
		}
		return p
	}
	if strings.HasPrefix(arg, "-") {
		return ""
	}
	if !filepath.IsAbs(arg) {
		arg = filepath.Join(cwd, arg)
	}
	return arg
}

func writableFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && writable(path)
}

// writable reports whether the user can write path. The sandbox may be more
// restricted, so this over-approximates what the agent can change.
func writable(path string) bool {
	const wOK = 2
	return syscall.Access(path, wOK) == nil
}
