package wrappers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaneSpecsPortsAndPersistentDeviceIdentity(t *testing.T) {
	root := t.TempDir()
	settings := LaneSettings{WrapperLanes: 3, WrapperBaseDir: "/data", WrapperPort: 12340, WrapperBinary: "/opt/wrapper/wrapper-lite-rootless"}
	lanes, err := LaneSpecs(settings, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(lanes) != 3 || lanes[0].Port != 12341 || lanes[1].Port != 12342 || lanes[2].Port != 12343 {
		t.Fatalf("lanes = %#v", lanes)
	}
	if lanes[0].DeviceInfo != "" {
		t.Fatalf("lane0 got an override: %q", lanes[0].DeviceInfo)
	}
	first := lanes[1].DeviceInfo
	again, err := LaneSpecs(settings, root)
	if err != nil {
		t.Fatal(err)
	}
	if again[1].DeviceInfo != first || again[1].DeviceInfo == again[2].DeviceInfo {
		t.Fatalf("identities not persistent/distinct: %q vs %#v", first, again)
	}
	id := strings.TrimPrefix(first, DeviceInfoPrefix+"/")
	content, err := os.ReadFile(filepath.Join(root, filepath.Base(lanes[1].BaseDir), DeviceIDFile))
	if err != nil || strings.TrimSpace(string(content)) != id {
		t.Fatalf("identity file = %q, %v", content, err)
	}
}

func TestSingleLaneKeepsHistoricalPort(t *testing.T) {
	lanes, err := LaneSpecs(LaneSettings{WrapperLanes: 1, WrapperBaseDir: "/data", WrapperPort: 12340, WrapperBinary: "/wrapper"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if lanes[0].Port != 12340 {
		t.Fatalf("port = %d", lanes[0].Port)
	}
}

func TestIdleLaneWarning(t *testing.T) {
	if IdleLaneWarning(2, 2) != "" {
		t.Fatal("unexpected warning")
	}
	if warning := IdleLaneWarning(4, 2); !strings.Contains(warning, "AMD_RIP_CONCURRENCY is the whole hub") {
		t.Fatalf("warning = %q", warning)
	}
}
