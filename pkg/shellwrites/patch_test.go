package shellwrites

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestPatch(t *testing.T) {
	dir := t.TempDir()
	in := func(name string) string { return filepath.Join(dir, name) }
	got, ok := Patch("*** Begin Patch\n*** Update File: a.go\n*** Move to: sub/b.go\n@@\n-*** Add File: no.go\n+x\r\n*** Add File: c d.go\r\n+y\n*** Delete File: "+in("e.go")+"\n*** End Patch\n", dir)
	want := []string{in("a.go"), in(filepath.Join("sub", "b.go")), in("c d.go"), in("e.go")}
	if !ok || !slices.Equal(got, want) {
		t.Errorf("got %v, %v; want %v", got, ok, want)
	}
	if got, ok := Patch("echo '*** Update File: a.go'", dir); ok || got != nil {
		t.Errorf("no patch: %v, %v", got, ok)
	}
}
