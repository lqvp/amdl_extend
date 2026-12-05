package wrappers

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const DeviceInfoPrefix = "Music/5.0.2/Android/10/Pixel 8/7663314/en-US/en-US"
const DeviceIDFile = "hub-device-id"

type LaneSpec struct {
	Index      int
	BaseDir    string
	Port       int
	DeviceInfo string
}

func (spec LaneSpec) ID() string { return fmt.Sprintf("lane%d", spec.Index) }

type LaneSettings struct {
	WrapperLanes   int
	RipConcurrency int
	WrapperBaseDir string
	WrapperPort    int
	WrapperBinary  string
}

func HostBaseDir(binary, baseDir string) string {
	return filepath.Join(filepath.Dir(binary), "rootfs", strings.TrimPrefix(filepath.Clean(baseDir), string(filepath.Separator)))
}

func LaneSpecs(settings LaneSettings, identityRoot string) ([]LaneSpec, error) {
	count := settings.WrapperLanes
	if count < 1 {
		count = 1
	}
	offset := 0
	if count > 1 {
		offset = 1
	}
	lanes := make([]LaneSpec, 0, count)
	for index := 0; index < count; index++ {
		if index == 0 {
			lanes = append(lanes, LaneSpec{Index: 0, BaseDir: settings.WrapperBaseDir, Port: settings.WrapperPort + offset})
			continue
		}
		baseDir := filepath.Join(filepath.Dir(settings.WrapperBaseDir), fmt.Sprintf("%s-%d", filepath.Base(settings.WrapperBaseDir), index))
		if filepath.IsAbs(settings.WrapperBaseDir) {
			baseDir = filepath.Join(filepath.Dir(settings.WrapperBaseDir), fmt.Sprintf("%s-%d", filepath.Base(settings.WrapperBaseDir), index))
		}
		hostBase := HostBaseDir(settings.WrapperBinary, baseDir)
		if identityRoot != "" {
			hostBase = filepath.Join(identityRoot, filepath.Base(baseDir))
		}
		deviceInfo, err := DeviceInfoFor(index, hostBase)
		if err != nil {
			return nil, err
		}
		lanes = append(lanes, LaneSpec{Index: index, BaseDir: baseDir, Port: settings.WrapperPort + offset + index, DeviceInfo: deviceInfo})
	}
	return lanes, nil
}

func DeviceInfoFor(index int, hostBase string) (string, error) {
	path := filepath.Join(hostBase, DeviceIDFile)
	content, err := os.ReadFile(path)
	existing := strings.TrimSpace(string(content))
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("cannot read lane %d's device identity at %s: %w", index, path, err)
	}
	if existing == "" {
		randomBytes := make([]byte, 8)
		if _, err := rand.Read(randomBytes); err != nil {
			return "", err
		}
		existing = hex.EncodeToString(randomBytes)
		if err := os.MkdirAll(hostBase, 0o777); err != nil {
			return "", identityWriteError(index, path, hostBase, err)
		}
		if err := os.WriteFile(path, []byte(existing+"\n"), 0o644); err != nil {
			return "", identityWriteError(index, path, hostBase, err)
		}
	}
	return DeviceInfoPrefix + "/" + existing, nil
}

func identityWriteError(index int, path, hostBase string, err error) error {
	return fmt.Errorf("cannot record lane %d's device identity at %s: %w. That path is inside the wrapper rootfs, so this usually means the wrapper data volume is not mounted; refusing to start it as a duplicate device", index, path, err)
}

func IdleLaneWarning(wrapperLanes, ripConcurrency int) string {
	if wrapperLanes <= ripConcurrency {
		return ""
	}
	idle := wrapperLanes - ripConcurrency
	return fmt.Sprintf("AMD_WRAPPER_LANES=%d but AMD_RIP_CONCURRENCY=%d: at most %d track(s) rip at once, so %d lane(s) will sit idle and the Apple device slots they hold buy nothing. AMD_RIP_CONCURRENCY is the whole hub's concurrency, not one device's -- raise it to at least %d to use every lane.", wrapperLanes, ripConcurrency, ripConcurrency, idle, wrapperLanes)
}
