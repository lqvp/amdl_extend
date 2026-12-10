package wrappers

import "fmt"

type LaneSpec struct {
	Index   int
	BaseDir string
	Port    int
}

func (spec LaneSpec) ID() string { return fmt.Sprintf("lane%d", spec.Index) }

type LaneSettings struct {
	WrapperLanes   int
	WrapperBaseDir string
	WrapperPort    int
}

func LaneSpecs(settings LaneSettings) ([]LaneSpec, error) {
	if settings.WrapperLanes != 1 {
		return nil, fmt.Errorf("AMD_WRAPPER_LANES must be 1, got %d: amcore-hiro-ts uses one account/device identity", settings.WrapperLanes)
	}
	return []LaneSpec{{Index: 0, BaseDir: settings.WrapperBaseDir, Port: settings.WrapperPort}}, nil
}
