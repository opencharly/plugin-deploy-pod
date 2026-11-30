package deploypod

import (
	"testing"

	"github.com/opencharly/spec/spec"
)

// TestResolvedSidecarFromSpec_CopiesVolumeNameAndPath: the spec's resolved sidecar volume has no
// Sharing field, so the explicit field copy is the COMPILE adaptation for the mount's new Sharing
// field; the empty Sharing is exclusive by construction, not a stripped input.
func TestResolvedSidecarFromSpec_CopiesVolumeNameAndPath(t *testing.T) {
	in := spec.ResolvedSidecar{
		Name: "tailscale",
		Volume: []spec.ResolvedSidecarVolume{
			{VolumeName: "state", ContainerPath: "/var/lib/tailscale"},
		},
	}
	got := resolvedSidecarFromSpec(in)
	if len(got.Volume) != 1 {
		t.Fatalf("volumes = %+v", got.Volume)
	}
	if got.Volume[0].VolumeName != "state" || got.Volume[0].ContainerPath != "/var/lib/tailscale" || got.Volume[0].Sharing != "" {
		t.Errorf("sidecar volume = %+v, want name/path copied and Sharing empty", got.Volume[0])
	}
}
