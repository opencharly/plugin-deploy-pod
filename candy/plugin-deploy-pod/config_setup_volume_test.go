package deploypod

// config_setup_volume_test.go — the deploy-volume precedence chain that remains after the D-VOL
// cutover: CLI --volume/--bind/--encrypt flags > the CHARLY_VOLUMES_<BOX> env var > the per-host
// overlay's persisted Volume. The project-authored `volume:` map is NOT a source: the cutover's
// schema refuses it at load, and the deployment's volumes are its `mount:` map (mount_resolve.go).

import (
	"context"
	"testing"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

func resolveVolumesForTest(t *testing.T, c *spec.PodConfigSetupRequest, dc *deploykit.DeployConfig) []spec.DeployVolume {
	t.Helper()
	got, err := resolveDeployVolumes(context.Background(), nil, c, &dc)
	if err != nil {
		t.Fatalf("resolveDeployVolumes: %v", err)
	}
	return got
}

func TestResolveDeployVolumes_CLIFlagsWin(t *testing.T) {
	t.Setenv("CHARLY_VOLUMES_VOL_PRECEDENCE", "envv")
	got := resolveVolumesForTest(t, &spec.PodConfigSetupRequest{Box: "vol-precedence", VolumeFlag: []string{"flagd:bind:/tmp/flagd"}}, nil)
	if len(got) != 1 || got[0].Name != "flagd" {
		t.Fatalf("a --volume flag must win over the env var and the overlay; got %+v", got)
	}
}

func TestResolveDeployVolumes_EnvWhenNoFlags(t *testing.T) {
	t.Setenv("CHARLY_VOLUMES_VOL_PRECEDENCE", "envv")
	got := resolveVolumesForTest(t, &spec.PodConfigSetupRequest{Box: "vol-precedence"}, nil)
	if len(got) != 1 || got[0].Name != "envv" {
		t.Fatalf("the CHARLY_VOLUMES_<BOX> env var is the second source; got %+v", got)
	}
}

func TestResolveDeployVolumes_OverlayLast(t *testing.T) {
	dc := &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{
		spec.DeployKey("vol-precedence", ""): {Volume: []spec.DeployVolume{{Name: "overlayv"}}},
	}}
	got := resolveVolumesForTest(t, &spec.PodConfigSetupRequest{Box: "vol-precedence"}, dc)
	if len(got) != 1 || got[0].Name != "overlayv" {
		t.Fatalf("the per-host overlay's persisted Volume is the last source; got %+v", got)
	}
}

func TestResolveDeployVolumes_NothingDeclared(t *testing.T) {
	got := resolveVolumesForTest(t, &spec.PodConfigSetupRequest{Box: "vol-precedence"}, nil)
	if len(got) != 0 {
		t.Fatalf("nothing declared must resolve to no volumes; got %+v", got)
	}
}
