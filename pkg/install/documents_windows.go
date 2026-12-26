//go:build windows

package install

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

func documents(home string) string {
	if dir, err := windows.KnownFolderPath(windows.FOLDERID_Documents, 0); err == nil {
		return dir
	}
	return filepath.Join(home, "Documents")
}
