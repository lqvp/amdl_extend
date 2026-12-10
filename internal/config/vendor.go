package config

import (
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

type vendorConfig struct {
	Download struct {
		DirPathFormat string `toml:"dirPathFormat"`
	} `toml:"download"`
}

func DownloadRootFromFormat(value string) (string, error) {
	if !strings.HasPrefix(value, "/") {
		return "", fmt.Errorf("download.dirPathFormat must be an absolute path")
	}
	if strings.Contains("/"+value+"/", "/../") || strings.HasSuffix(value, "/..") {
		return "", fmt.Errorf("download.dirPathFormat must not contain '..'")
	}
	prefix := strings.SplitN(value, "{", 2)[0]
	prefix = strings.TrimRight(prefix, "/")
	if prefix == "" {
		prefix = "/"
	}
	if !path.IsAbs(prefix) {
		return "", fmt.Errorf("download.dirPathFormat has no absolute static root")
	}
	return path.Clean(prefix), nil
}

func ValidateDownloadRoot(configPath string, libraryRoots []string) error {
	configValue := "<unavailable>"
	rootsText := strings.Join(libraryRoots, ", ")
	if rootsText == "" {
		rootsText = "<none>"
	}
	var reason string
	data, err := os.ReadFile(configPath)
	if err != nil {
		reason = err.Error()
	} else {
		var parsed vendorConfig
		if err := toml.Unmarshal(data, &parsed); err != nil {
			reason = err.Error()
		} else if parsed.Download.DirPathFormat == "" {
			reason = "download.dirPathFormat is missing"
		} else {
			configValue = parsed.Download.DirPathFormat
			writeRoot, err := DownloadRootFromFormat(configValue)
			if err != nil {
				reason = err.Error()
			} else {
				contained := false
				for _, configured := range libraryRoots {
					root := path.Clean(configured)
					if root == "/" || writeRoot == root || strings.HasPrefix(writeRoot, root+"/") {
						contained = true
						break
					}
				}
				if contained {
					return nil
				}
				reason = fmt.Sprintf("write root %s is outside all configured library roots", writeRoot)
			}
		}
	}
	return fmt.Errorf("unsafe vendor download path: [download].dirPathFormat=%q; AMD_LIBRARY_ROOTS=[%s]; config=%s: %s", configValue, rootsText, configPath, reason)
}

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
