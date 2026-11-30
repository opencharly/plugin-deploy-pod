package deploypod

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencharly/spec/spec"
)

// TestResolveDeployVolumeBacking_RejectsInvalidPlacements: the plugin's ONE resolver seam rejects
// an undeclared placement and a bind without host; a valid placement resolves.
func TestResolveDeployVolumeBacking_RejectsInvalidPlacements(t *testing.T) {
	label := []spec.VolumeMount{
		{VolumeName: "charly-app-data", ContainerPath: "/data"},
		{VolumeName: "charly-app-models", ContainerPath: "/models", Sharing: "shared"},
	}
	if _, binds, err := resolveDeployVolumeBacking("app", "app", "", label, []spec.DeployVolume{{Name: "data", Type: "bind", Host: "/srv/data"}}, "/enc", "/vols"); err != nil {
		t.Fatalf("valid placement rejected: %v", err)
	} else if len(binds) != 1 || binds[0].Name != "data" {
		t.Errorf("binds = %+v, want the data bind", binds)
	}
	if _, _, err := resolveDeployVolumeBacking("app", "app", "", label, []spec.DeployVolume{{Name: "data", Type: "bind"}}, "/enc", "/vols"); err == nil || !strings.Contains(err.Error(), "requires host") {
		t.Errorf("bind without host = %v, want 'requires host'", err)
	}
	if _, _, err := resolveDeployVolumeBacking("app", "app", "", label, []spec.DeployVolume{{Name: "nope"}}, "/enc", "/vols"); err == nil || !strings.Contains(err.Error(), "not declared") {
		t.Errorf("undeclared placement = %v, want 'not declared'", err)
	}
}

// TestSharedSeedLockDir pins the plugin's state-root lock directory for shared seeding.
func TestSharedSeedLockDir(t *testing.T) {
	got, err := sharedSeedLockDir()
	if err != nil {
		t.Fatalf("sharedSeedLockDir: %v", err)
	}
	if filepath.Base(got) != "locks" {
		t.Errorf("sharedSeedLockDir = %q, want a .../locks path", got)
	}
}
