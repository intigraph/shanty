// Package forgelint runs scripts/forge_lint.py with the ordinary Go tests, so a
// comparison with a forge's name cannot return to caller code unnoticed.
//
// The script is an unchanged copy of tools/forge_lint.py in intigraph/.github.
package forgelint

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func python(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("python3")
	if err != nil {
		// A skip in CI would read as a pass.
		if os.Getenv("CI") != "" {
			t.Fatal("python3 is required to run the forge lint")
		}
		t.Skip("python3 not found")
	}
	return path
}

func lint(t *testing.T, script, dir string) (string, int) {
	t.Helper()
	cmd := exec.Command(python(t), script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

func root(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestNoForgeComparisons(t *testing.T) {
	dir := root(t)
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("the forge lint needs a Git checkout")
		}
		t.Skip("not a Git checkout")
	}
	// Go caches a passing test and cannot see what the script reads. Look at every
	// file here, so that a change to any of them runs the test again.
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == ".git" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		_, err = os.Lstat(path)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, code := lint(t, filepath.Join(dir, "scripts", "forge_lint.py"), dir); code != 0 {
		t.Fatalf("exit %d; ask a provider method instead of comparing a forge's name:\n%s", code, out)
	}
}

func TestLintFindsForgeComparisons(t *testing.T) {
	script := filepath.Join(root(t), "scripts", "forge_lint.py")
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Assembled here so that this file does not contain a finding itself.
	hub, forgejo, lab := `"git`+`hub"`, `"for`+`gejo"`, `"git`+`lab"`

	git("init", "-q")
	write("caller.go", "package p\n\nvar forge = "+hub+" // naming a forge is fine\n")
	git("add", ".")
	if out, code := lint(t, script, dir); code != 0 {
		t.Fatalf("a plain name was refused, exit %d:\n%s", code, out)
	}

	write("caller.go", "package p\n\nfunc f(forge string) bool {\n\tif forge == "+hub+
		" {\n\t\treturn true\n\t}\n\tswitch forge {\n\tcase "+forgejo+":\n\t}\n\treturn "+lab+" != forge\n}\n")
	write("caller.sh", "[ \"$forge\" = "+hub+" ]\n")
	git("add", ".")
	out, code := lint(t, script, dir)
	if code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	}
	for _, want := range []string{"caller.go:4:", "caller.go:8:", "caller.go:10:", "caller.sh:1:"} {
		if !strings.Contains(out, want) {
			t.Errorf("no finding at %s\n%s", want, out)
		}
	}
	if got := strings.Count(out, "\n"); got != 4 {
		t.Errorf("%d findings, want 4:\n%s", got, out)
	}
}
