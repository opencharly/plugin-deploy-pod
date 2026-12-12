package deploypod

// config_setup_volume_test.go — the `volume:` placements the label chain applies: the per-host
// record's persisted `volume:` list. The placement flags and CHARLY_VOLUMES_<BOX> are not a source
// (they are the command-line layer of the `mount:` map, mount_flags_test.go), and the
// project-authored `volume:` map is refused at load (the deployment's volumes are its `mount:` map,
// mount_resolve.go).

import (
	"testing"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

func resolveVolumesForTest(t *testing.T, c *spec.PodConfigSetupRequest, dc *deploykit.DeployConfig) []spec.DeployVolume {
	t.Helper()
	got, err := resolveDeployVolumes(c, &dc)
	if err != nil {
		t.Fatalf("resolveDeployVolumes: %v", err)
	}
	return got
}

func TestResolveDeployVolumes_OverlayIsTheSource(t *testing.T) {
	dc := &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{
		spec.DeployKey("vol-precedence", ""): {Volume: []spec.DeployVolume{{Name: "overlayv"}}},
	}}
	got := resolveVolumesForTest(t, &spec.PodConfigSetupRequest{Box: "vol-precedence"}, dc)
	if len(got) != 1 || got[0].Name != "overlayv" {
		t.Fatalf("the per-host overlay's persisted Volume is the only source; got %+v", got)
	}
}

// A placement flag or CHARLY_VOLUMES_<BOX> does not reach the label chain: it is a mount-map layer.
func TestResolveDeployVolumes_FlagsAreNotASource(t *testing.T) {
	t.Setenv("CHARLY_VOLUMES_VOL_PRECEDENCE", "envv")
	got := resolveVolumesForTest(t, &spec.PodConfigSetupRequest{Box: "vol-precedence", VolumeFlag: []string{"flagd:bind:/tmp/flagd"}, Bind: []string{"b"}, Encrypt: []string{"e"}}, nil)
	if len(got) != 0 {
		t.Fatalf("flags and the env var must not reach the label chain; got %+v", got)
	}
}

func TestResolveDeployVolumes_NothingDeclared(t *testing.T) {
	got := resolveVolumesForTest(t, &spec.PodConfigSetupRequest{Box: "vol-precedence"}, nil)
	if len(got) != 0 {
		t.Fatalf("nothing declared must resolve to no volumes; got %+v", got)
	}
}
