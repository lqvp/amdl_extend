package config

import (
	"fmt"
	"path"
	"strings"
)

func ValidateStaticDownloadRoot(root string, libraryRoots []string) error {
	if !path.IsAbs(root) {
		return fmt.Errorf("AMD_TS_DOWNLOAD_ROOT must be an absolute path, got %q", root)
	}
	writeRoot := path.Clean(root)
	for _, configured := range libraryRoots {
		libraryRoot := path.Clean(configured)
		if libraryRoot == "/" || writeRoot == libraryRoot || strings.HasPrefix(writeRoot, libraryRoot+"/") {
			return nil
		}
	}
	return fmt.Errorf("AMD_TS_DOWNLOAD_ROOT %s is outside all configured library roots [%s]", writeRoot, strings.Join(libraryRoots, ", "))
}
