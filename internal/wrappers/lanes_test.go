package wrappers

import "testing"

func TestLaneSpecsIsAlwaysSingleLane(t *testing.T) {
	lanes, err := LaneSpecs(LaneSettings{WrapperLanes: 1, WrapperBaseDir: "/data/wrapper", WrapperPort: 12340})
	if err != nil {
		t.Fatal(err)
	}
	if len(lanes) != 1 || lanes[0].Index != 0 || lanes[0].BaseDir != "/data/wrapper" || lanes[0].Port != 12340 {
		t.Fatalf("lanes=%#v", lanes)
	}
}

func TestLaneSpecsRejectsMultipleLanes(t *testing.T) {
	if _, err := LaneSpecs(LaneSettings{WrapperLanes: 2, WrapperBaseDir: "/data/wrapper", WrapperPort: 12340}); err == nil {
		t.Fatal("multiple lanes accepted")
	}
}
