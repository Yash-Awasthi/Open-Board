package shellwrites

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// check compares targets as slash paths relative to the folder.
func check(t *testing.T, powershell bool, cases map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for command, want := range cases {
		var got []string
		for _, p := range Targets(command, powershell, dir) {
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, filepath.ToSlash(rel))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q: got %q, want %q", command, got, want)
		}
	}
}

func TestPOSIX(t *testing.T) {
	check(t, false, map[string]string{
		"echo hi > src/a.py":                        "src/a.py",
		"echo hi >>src/a.py 2>&1":                   "src/a.py",
		"make 2> build.log":                         "build.log",
		"cmd &> out.txt":                            "out.txt",
		"cat a | tee -a b c":                        "b c",
		"sed -i 's/a/b/' x.py":                      "x.py",
		"sed -i.bak -e s/a/b/ x.py y.py":            "x.py y.py",
		"sed -ni 's/a/b/p' f":                       "f",
		"perl -pi -e 's/a/b/' x.pl":                 "x.pl",
		"rm -f a.txt 'b c.txt'":                     "a.txt b c.txt",
		"mv old.py new.py":                          "old.py new.py",
		"cp src/a.py dst/a.py":                      "dst/a.py",
		"dd if=x of=disk.img":                       "disk.img",
		"gofmt -w a.go b.go":                        "a.go b.go",
		"curl -s https://x.y -o data.json":          "data.json",
		"FOO=1 sudo rm a":                           "a",
		"if true; then rm a; else rm b; fi":         "a b",
		"for f in 1; do touch a; done":              "a",
		"cd src && cd lib && rm x":                  "src/lib/x",
		"cd src || rm x":                            "x src/x",
		"cd && rm x":                                "x",
		"cd $D; rm x":                               "x",
		"(cd src; rm x); rm y":                      "src/x y src/y",
		"cd src; popd; rm x":                        "src/x x",
		"bash -lc 'cd src && rm x'":                 "src/x",
		"rm locked; echo 'dangling":                 "locked",
		"echo $'it\\'s'; rm a":                      "a",
		"echo \"a \\\" b\"; rm a":                   "a",
		"echo hi # don't\nrm a":                     "a",
		"rm \\\n a":                                 "a",
		"cat <<'EOF' > n.md\nrm x\nit's\nEOF\nrm b": "n.md b",
		"cat <<-EOF\n\trm x\n\tEOF\nrm b":           "b",
		"cat <<A <<B\nrm x\nA\nrm y\nB\nrm b":       "b",
		"cat <<EOF\nrm a":                           "a", // no end, so nothing is known to be data
		"git checkout -- a b":                       "a b",
		"git checkout .":                            ".",
		"git -C sub restore a":                      "sub/a",
		"git rm a":                                  "a",
		"git clean -fd":                             ".",
	})
}

func TestPOSIXCommandsThatWriteNothing(t *testing.T) {
	cases := map[string]string{}
	for _, command := range []string{"", "ls -la", "sed 's/a/b/' a", "echo hi 2>&1", "echo hi > /dev/null", "echo $X > $OUT",
		`echo "a; rm b; c"`, `git commit -m "> fix"`, "git status", "git checkout main", "git restore --staged a",
		"git rm --cached a", "git clean -nd", "git stash list", "git reset HEAD~1", "gofmt -l .", "cat < in.txt", "grep rm a",
		"rm *.nothing", "echo 'unbalanced", "perl -MFile::Basename -e 'print 1' f"} {
		cases[command] = ""
	}
	check(t, false, cases)
}

func TestPowerShell(t *testing.T) {
	check(t, true, map[string]string{
		"Set-Content -Path src/a.py -Value 'x'":             "src/a.py",
		"set-content src/a.py 'x' -Encoding utf8":           "src/a.py",
		"'x' | Out-File -FilePath log.txt -Append":          "log.txt",
		"Remove-Item -Rec -Force a, 'b c'":                  "a b c",
		"Remove-Item a -Confirm:$false":                     "a",
		"Move-Item a.txt b.txt":                             "a.txt b.txt",
		"Copy-Item -Path a.txt -Dest b.txt":                 "b.txt",
		"echo x > out.txt":                                  "out.txt",
		"$n = Remove-Item a":                                "a",
		"if ($x) { Remove-Item a } else { ni b }":           "a b",
		"Set-Location sub; Set-Content a x":                 "sub/a",
		"Push-Location sub; ni a; Pop-Location; ni b":       "sub/a sub/b b",
		"[IO.File]::WriteAllText('a.txt', 'b')":             "a.txt",
		"[System.IO.File]::Move('a', 'b')":                  "b a",
		"[IO.File]::ReadAllText('a.txt')":                   "",
		"$t=@'\nit's Remove-Item x\n'@\nRemove-Item a":      "a",
		"Set-Content a @\"\nRemove-Item \"x\"\n\"@; ni b":   "a b",
		"# don't\nRemove-Item a":                            "a",
		"<# it's #> Remove-Item a":                          "a",
		"\"`\"\" ; Remove-Item a":                           "a",
		"'it''s' ; Remove-Item a":                           "a",
		"\"$(Get-Date \"x\")\" ; Remove-Item a":             "a",
		"\u2018x\u2019 ; Remove-Item a":                     "a",
		"Remove-Item `\n a":                                 "a",
		"Set-Content a 1 # Remove-Item b":                   "a",
		"git restore a 2>$null":                             "a",
		"powershell -NoProfile -Command \"Remove-Item a\"":  "a",
		"Get-Content a; Get-ChildItem; Write-Output 'rm b'": "",
		"Set-Content $path x":                               "",
	})
}

func TestTargetsAreRealPlaces(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.tmp", "b.tmp", "[id].tsx", "i"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "src", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	in := func(names ...string) (out []string) {
		for _, n := range names {
			out = append(out, filepath.Join(dir, n))
		}
		return out
	}
	for _, c := range []struct {
		command, dir string
		want         []string
	}{
		{"rm *.tmp", dir, in("a.tmp", "b.tmp")},
		{"rm '[id].tsx'", dir, in("[id].tsx")},
		{"git reset --hard", filepath.Join(dir, "src", "lib"), in("")},
		{"git stash", filepath.Join(dir, "src"), in("")},
		{"rm " + filepath.ToSlash(filepath.Join(dir, "x")), "", in("x")},
		{"rm x", "", nil}, // the folder is unknown
	} {
		if got := Targets(c.command, false, c.dir); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.command, got, c.want)
		}
	}
}

func TestGitBashPaths(t *testing.T) {
	want := map[string]string{"/c/work/a": "C:/work/a", "/d": "D:/", "/tmp/a": "/tmp/a", "a/b": "a/b"}
	for path, native := range want {
		if runtime.GOOS != "windows" {
			native = path
		}
		if got := Native(path); got != native {
			t.Errorf("%s: %s", path, got)
		}
	}
	if runtime.GOOS == "windows" {
		if got := Targets("rm /tmp/a && cd /c/w && rm b", false, `D:\x`); !slices.Equal(got, []string{`C:\w\b`}) {
			t.Errorf("got %q", got)
		}
	}
}

func TestLongAndBrokenCommandsStayFast(t *testing.T) {
	start := time.Now()
	Targets(strings.Repeat("echo x > f\n", 5000), false, t.TempDir())
	Targets("echo '\n"+strings.Repeat("x <<E\n", 5000), false, "")
	Targets(strings.Repeat(`"$(`, 5000)+"; Remove-Item a", true, "")
	Targets(strings.Repeat("<<E\n", 3000), false, "")
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s", took)
	}
}
