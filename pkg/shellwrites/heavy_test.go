package shellwrites

import "testing"

func TestHeavy(t *testing.T) {
	for command, want := range map[string]bool{
		"go test ./...":                         true,
		"cd /c/work && CGO_ENABLED=0 go vet ./": true,
		"npm run build -- --prod | tail -5":     true,
		"pnpm test":                             true,
		"npx.cmd vitest run":                    true,
		"/usr/bin/make":                         true,
		"python3 -m pytest -q":                  true,
		"ob run -- go test ./...":               false,
		"go version":                            false,
		"go testify":                            false,
		"npm run dev":                           false,
		"npm install":                           false,
		"echo go test":                          false,
		`git commit -m "make it build"`:         false,
		"":                                      false,
	} {
		if got := Heavy(command, false); got != want {
			t.Errorf("Heavy(%q) = %v", command, got)
		}
	}
	if !Heavy(`Set-Location C:\work; & 'C:\Go\bin\go.exe' build ./...`, true) || Heavy(`Get-Content make`, true) {
		t.Error("PowerShell commands")
	}
}
