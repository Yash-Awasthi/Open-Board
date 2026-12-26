package shellwrites

import (
	"path/filepath"
	"strings"
)

// Patch lists the files an apply_patch text changes, creates, deletes or moves.
// It reports false when text holds no such patch.
func Patch(text, dir string) ([]string, bool) {
	_, patch, ok := strings.Cut(text, "*** Begin Patch")
	if !ok {
		return nil, false
	}
	var paths []string
	for _, line := range strings.Split(patch, "\n") {
		for _, head := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: ", "*** Move to: "} {
			if path, ok := strings.CutPrefix(line, head); ok {
				if path = Native(strings.TrimSpace(path)); !filepath.IsAbs(path) {
					path = filepath.Join(Native(dir), path)
				}
				paths = append(paths, path)
			}
		}
	}
	return paths, true
}
