// Package shellwrites finds the files a shell command would change, so that a
// lock on them holds for more than the edit tools.
//
// It knows the usual ways: redirection, tee, sed -i, rm, mv, git restore,
// Set-Content and their like. It does not see through variables or into scripts
// that write files themselves, so a lock remains an agreement and not a fence.
package shellwrites

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// maxTargets bounds what one command can name through patterns.
const maxTargets = 200

// Targets returns the absolute paths that command, run in dir, would write,
// move or delete. A folder stands for everything in it.
func Targets(command string, powershell bool, dir string) []string {
	s := scan{powershell: powershell, start: Native(dir), dirs: []string{Native(dir)}}
	s.run(command, 0)
	var out []string
	for _, path := range s.found {
		paths := []string{path}
		if strings.ContainsAny(path, "*?[") {
			if _, err := os.Lstat(path); err != nil { // app/[id].tsx is a name
				paths, _ = filepath.Glob(path)
			}
		}
		for _, p := range paths {
			if p = filepath.Clean(p); len(out) < maxTargets && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

var gitBashPath = regexp.MustCompile(`^/([a-zA-Z])(/|$)`)

// Native turns Git Bash's /c/work into C:/work on Windows, where the system
// would take it for a folder named c.
func Native(path string) string {
	if m := gitBashPath.FindStringSubmatch(path); m != nil && runtime.GOOS == "windows" {
		return strings.ToUpper(m[1]) + ":/" + path[len(m[0]):]
	}
	return path
}

type scan struct {
	powershell bool
	// dirs are the folders the next command may run in: more than one when it
	// is not certain that a cd took effect.
	dirs  []string
	start string
	found []string
}

func (s *scan) run(command string, depth int) {
	if depth > 3 {
		return
	}
	lex := lexPOSIX
	if s.powershell {
		lex = lexPowerShell
	}
	var (
		words []token
		outer [][]string // dirs outside each open parenthesis
		call  string     // the .NET method whose arguments come next
	)
	end := func(sep string) {
		s.command(words, sep, call, depth)
		call = ""
		if n := len(words); sep == "(" && n > 0 {
			if m := writeMethod.FindStringSubmatch(words[n-1].text); m != nil {
				call = strings.ToLower(m[1])
			}
		}
		words = nil
	}
	tokens := lex(command)
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		next := token{op: true}
		if i+1 < len(tokens) {
			next = tokens[i+1]
		}
		switch {
		case !t.op:
			words = append(words, t)
		case strings.Contains(t.text, ">"):
			if n := len(words); n > 0 && (words[n-1].text == "*" || strings.Trim(words[n-1].text, "0123456789") == "") {
				words = words[:n-1] // the 2 of 2>file
			}
			if !strings.HasSuffix(t.text, "&") && !next.op {
				s.write(next.text)
			}
			if !next.op {
				i++
			}
		case strings.Contains(t.text, "<"):
			if !next.op {
				i++
			}
		default:
			end(t.text)
			switch t.text {
			case "(":
				outer = append(outer, slices.Clone(s.dirs))
			case ")":
				if n := len(outer); n > 0 {
					s.dirs, outer = union(outer[n-1], s.dirs), outer[:n-1]
				}
			}
		}
	}
	end("")
}

var writeMethod = regexp.MustCompile(`(?i)\]::(WriteAll|AppendAll|Delete|Move|Copy|Create|OpenWrite)\w*$`)

func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, d := range b {
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// write records a target in every folder the command may run in.
func (s *scan) write(target string) { s.writeIn("", target) }

func (s *scan) writeIn(sub, target string) {
	low := strings.ToLower(target)
	if target == "" || low == "nul" || strings.HasPrefix(target, "/dev/") || strings.ContainsAny(target, "$`{}") {
		return
	}
	for _, dir := range s.dirs {
		if sub != "" {
			if dir = resolve(dir, sub); dir == "" {
				continue
			}
		}
		if path := resolve(dir, target); path != "" {
			s.found = append(s.found, path)
		}
	}
}

// resolve joins path to dir. It is empty for a place this program cannot name,
// such as /tmp under Git Bash.
func resolve(dir, path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, path[1:])
	}
	path = Native(path)
	switch {
	case filepath.IsAbs(path):
		return path
	case strings.HasPrefix(path, "/") || dir == "":
		return ""
	}
	return filepath.Join(dir, path)
}

var (
	// prefixes do not change which program runs.
	prefixes = set("sudo env command nohup time exec builtin xargs then do else elif if while until ! { &")
	assign   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	changeTo = set("cd pushd chdir set-location sl push-location")
	sedWrite = regexp.MustCompile(`^(-[nErsuz]*i|--in-place(=|$))`)
	perlEdit = regexp.MustCompile(`^-[nplaswtTUWXc]*i`)
)

func set(names string) map[string]bool {
	out := map[string]bool{}
	for _, n := range strings.Fields(names) {
		out[n] = true
	}
	return out
}

func (s *scan) command(tokens []token, sep, call string, depth int) {
	if s.powershell && len(tokens) > 1 && tokens[1].text == "=" {
		tokens = tokens[2:]
	}
	for len(tokens) > 0 && (prefixes[tokens[0].text] || assign.MatchString(tokens[0].text)) {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return
	}
	words := make([]string, len(tokens))
	for i, t := range tokens {
		words[i] = t.text
	}
	switch call {
	case "":
	case "copy":
		if len(words) > 1 {
			s.write(words[1])
		}
		return
	case "move":
		if len(words) > 1 {
			s.write(words[1])
		}
		fallthrough
	default:
		s.write(words[0])
		return
	}
	name := strings.TrimSuffix(strings.ToLower(words[0][strings.LastIndexAny(words[0], `/\`)+1:]), ".exe")
	switch {
	case changeTo[name]:
		s.changeDir(words[1:], sep)
	case name == "popd" || name == "pop-location":
		s.dirs = union(s.dirs, []string{s.start})
	case name == "git":
		s.git(words[1:])
	case name == "bash" || name == "sh" || name == "pwsh" || name == "powershell":
		s.inner(name, words[1:], depth)
	case s.powershell && cmdlets[name] != "":
		s.cmdlet(cmdlets[name], tokens[1:])
	default:
		for _, target := range written(name, words[1:]) {
			s.write(target)
		}
	}
}

// inner reads the command given to another shell.
func (s *scan) inner(name string, args []string, depth int) {
	power := name == "pwsh" || name == "powershell"
	for i, a := range args[:max(0, len(args)-1)] {
		low := strings.ToLower(a)
		if !power && strings.HasPrefix(a, "-") && strings.HasSuffix(a, "c") || power && len(low) > 1 && strings.HasPrefix("-command", low) {
			inner := scan{powershell: power, start: s.start, dirs: s.dirs}
			if power {
				inner.run(strings.Join(args[i+1:], " "), depth+1)
			} else {
				inner.run(args[i+1], depth+1)
			}
			s.found = append(s.found, inner.found...)
			return
		}
	}
}

func (s *scan) changeDir(args []string, sep string) {
	args = operands(args)
	var moved []string
	for _, dir := range s.dirs {
		if len(args) == 1 && !strings.ContainsAny(args[0], "$`*?") {
			if to := resolve(dir, args[0]); to != "" {
				moved = append(moved, to)
			}
		}
	}
	certain := len(moved) > 0 && (sep == "&&" || sep == ";" || sep == "\n" || sep == ")")
	if certain {
		s.dirs = moved
	} else {
		s.dirs = union(s.dirs, moved)
	}
}

func operands(args []string) []string {
	var out []string
	for i, a := range args {
		if a == "--" {
			return append(out, args[i+1:]...)
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			out = append(out, a)
		}
	}
	return out
}

// written returns what a program run with args changes.
func written(name string, args []string) []string {
	has := func(flags ...string) bool {
		return slices.ContainsFunc(args, func(a string) bool { return slices.Contains(flags, a) })
	}
	after := func(flags ...string) (out []string) {
		for i, a := range args[:max(0, len(args)-1)] {
			if slices.Contains(flags, a) {
				out = append(out, args[i+1])
			}
		}
		return out
	}
	switch name {
	case "rm", "rmdir", "unlink", "shred", "touch", "truncate", "mv", "tee":
		return operands(args)
	case "cp", "install", "ln", "rsync":
		if ops := operands(args); len(ops) > 1 {
			return ops[len(ops)-1:]
		}
	case "sed", "perl":
		return editedInPlace(name, args)
	case "dd":
		for _, a := range args {
			if file, ok := strings.CutPrefix(a, "of="); ok {
				return []string{file}
			}
		}
	case "gofmt", "goimports", "prettier", "eslint":
		if has("-w", "--write", "--fix") {
			return operands(args)
		}
	case "curl":
		return after("-o", "--output")
	case "wget":
		return after("-O", "--output-document")
	}
	return nil
}

func editedInPlace(name string, args []string) []string {
	flag := sedWrite
	if name == "perl" {
		flag = perlEdit
	}
	if !slices.ContainsFunc(args, flag.MatchString) {
		return nil
	}
	var files []string
	script := false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-e" || a == "-f" || a == "-E" && name == "perl" || a == "-pe" || a == "--expression" || a == "--file":
			script = true
			i++
		case strings.HasPrefix(a, "-"):
		default:
			files = append(files, a)
		}
	}
	if !script && len(files) > 0 {
		return files[1:] // the first is the script
	}
	return files
}

// git finds the commands that throw away or rewrite files others may be editing.
func (s *scan) git(args []string) {
	sub := ""
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if (args[0] == "-C" || args[0] == "-c") && len(args) > 1 {
			if args[0] == "-C" {
				sub = args[1]
			}
			args = args[1:]
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return
	}
	verb, args := args[0], args[1:]
	has := func(flag string) bool { return slices.Contains(args, flag) }
	switch verb {
	case "rm":
		if has("--cached") {
			return
		}
		fallthrough
	case "mv":
		for _, target := range operands(args) {
			s.writeIn(sub, target)
		}
	case "restore":
		if has("--staged") && !has("--worktree") || has("-S") && !has("-W") {
			return
		}
		for _, target := range operands(args) {
			s.writeIn(sub, target)
		}
	case "checkout":
		if i := slices.Index(args, "--"); i >= 0 {
			for _, target := range args[i+1:] {
				s.writeIn(sub, target)
			}
		} else if has(".") {
			s.writeIn(sub, ".")
		}
	case "reset":
		if has("--hard") {
			s.repository(sub)
		}
	case "clean":
		dry := func(a string) bool {
			return a == "--dry-run" || strings.HasPrefix(a, "-") && a[1] != '-' && strings.Contains(a, "n")
		}
		if slices.ContainsFunc(args, func(a string) bool { return len(a) > 1 && dry(a) }) {
			return
		}
		targets := operands(args)
		if len(targets) == 0 {
			targets = []string{"."}
		}
		for _, target := range targets {
			s.writeIn(sub, target)
		}
	case "stash":
		if len(args) == 0 || args[0] == "push" || args[0] == "save" || strings.HasPrefix(args[0], "-") {
			s.repository(sub)
		}
	}
}

// repository records the whole checkout that contains the current folder.
func (s *scan) repository(sub string) {
	for _, dir := range s.dirs {
		if sub != "" {
			dir = resolve(dir, sub)
		}
		for dir != "" {
			if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
				s.found = append(s.found, dir)
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
}

// cmdlets maps each cmdlet and alias that writes to what it does with its paths.
var cmdlets = map[string]string{
	"set-content": "path", "sc": "path", "add-content": "path", "ac": "path", "clear-content": "path", "clc": "path",
	"out-file": "path", "tee-object": "path", "tee": "path", "export-csv": "path", "epcsv": "path",
	"new-item": "path", "ni": "path", "rename-item": "path", "ren": "path", "rni": "path",
	"remove-item": "path", "rm": "path", "ri": "path", "del": "path", "erase": "path", "rd": "path", "rmdir": "path",
	"move-item": "move", "mi": "move", "move": "move", "mv": "move",
	"copy-item": "copy", "cpi": "copy", "copy": "copy", "cp": "copy",
}

var switches = []string{"-force", "-recurse", "-append", "-nonewline", "-whatif", "-confirm", "-passthru", "-noclobber", "-notypeinformation", "-usetransaction"}

// cmdlet reads parameters, which PowerShell lets one shorten.
func (s *scan) cmdlet(kind string, args []token) {
	short := func(param, full string) bool { return len(param) > 2 && strings.HasPrefix(full, param) }
	var positional [][]string
	var source, dest []string
	for i := 0; i < len(args); {
		param := ""
		if strings.HasPrefix(args[i].text, "-") {
			param = strings.ToLower(args[i].text)
			i++
			if strings.Contains(param, ":") || slices.ContainsFunc(switches, func(s string) bool { return short(param, s) }) {
				continue
			}
		}
		var value []string
		for ; i < len(args) && (len(value) == 0 || args[i].list); i++ {
			value = append(value, args[i].text)
		}
		switch {
		case param == "":
			positional = append(positional, value)
		case short(param, "-path") || short(param, "-literalpath") || short(param, "-filepath"):
			source = value
		case short(param, "-destination"):
			dest = value
		}
	}
	if source == nil && len(positional) > 0 {
		source, positional = positional[0], positional[1:]
	}
	if dest == nil && len(positional) > 0 && kind != "path" {
		dest = positional[0]
	}
	if kind == "copy" {
		source = nil // only read
	}
	for _, target := range append(source, dest...) {
		s.write(target)
	}
}
