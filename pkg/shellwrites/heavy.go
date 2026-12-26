package shellwrites

import (
	"slices"
	"strings"
)

// heavy maps a program to the first arguments that make it a build or a test
// suite. No arguments means that it always is one. The list is short because a
// false alarm costs the reader more than a missed one.
var heavy = map[string][]string{
	"go":     {"test", "build", "vet", "install", "generate"},
	"cargo":  {"build", "test", "check", "clippy", "bench", "nextest", "doc"},
	"npm":    {"test", "build", "run test", "run build", "run lint", "run typecheck"},
	"npx":    {"jest", "vitest", "tsc", "playwright", "eslint"},
	"uv":     {"run pytest", "run mypy"},
	"python": {"-m pytest"},
	"dotnet": {"build", "test", "publish"},
	"bazel":  {"build", "test"},
	"swift":  {"build", "test"},
	"cmake":  {"--build"},
	"docker": {"build", "compose build"},
	"make":   nil, "ninja": nil, "ctest": nil, "msbuild": nil, "pytest": nil, "tox": nil, "nox": nil, "jest": nil,
	"vitest": nil, "tsc": nil, "mvn": nil, "gradle": nil, "gradlew": nil, "xcodebuild": nil, "golangci-lint": nil,
}

var sameAs = map[string]string{"pnpm": "npm", "yarn": "npm", "bun": "npm", "bunx": "npx", "python3": "python", "py": "python", "gmake": "make"}

// Heavy reports whether a command starts a build or a test suite, which several
// sessions had better not do at once.
func Heavy(command string, powershell bool) bool {
	lex := lexPOSIX
	if powershell {
		lex = lexPowerShell
	}
	var words []string
	for _, t := range append(lex(command), token{op: true}) {
		if !t.op {
			words = append(words, t.text)
			continue
		}
		if heavyProgram(words) {
			return true
		}
		words = nil
	}
	return false
}

func heavyProgram(words []string) bool {
	for len(words) > 0 && (prefixes[words[0]] || assign.MatchString(words[0])) {
		words = words[1:]
	}
	if len(words) == 0 {
		return false
	}
	name := strings.ToLower(words[0][strings.LastIndexAny(words[0], `/\`)+1:])
	for _, ext := range []string{".exe", ".cmd", ".bat"} {
		name = strings.TrimSuffix(name, ext)
	}
	if same := sameAs[name]; same != "" {
		name = same
	}
	kinds, known := heavy[name]
	args := strings.Join(words[1:], " ") + " "
	return known && (kinds == nil || slices.ContainsFunc(kinds, func(k string) bool { return strings.HasPrefix(args, k+" ") }))
}
