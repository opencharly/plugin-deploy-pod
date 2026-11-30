package deploypod

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// TestValidateResolvedVolumes_RejectsInvalidPlacements: the plugin's resolution path now calls
// this validator; a bind without host and an undeclared name are rejected.
func TestValidateResolvedVolumes_RejectsInvalidPlacements(t *testing.T) {
	label := []spec.VolumeMount{
		{VolumeName: "charly-app-data", ContainerPath: "/data"},
		{VolumeName: "charly-app-models", ContainerPath: "/models", Sharing: "shared"},
	}
	if err := deploykit.ValidateResolvedVolumes("app", "app", "", label, []spec.DeployVolume{{Name: "data", Type: "bind", Host: "/srv/data"}}); err != nil {
		t.Fatalf("valid placement rejected: %v", err)
	}
	if err := deploykit.ValidateResolvedVolumes("app", "app", "", label, []spec.DeployVolume{{Name: "data", Type: "bind"}}); err == nil || !strings.Contains(err.Error(), "requires host") {
		t.Errorf("bind without host = %v, want 'requires host'", err)
	}
	if err := deploykit.ValidateResolvedVolumes("app", "app", "", label, []spec.DeployVolume{{Name: "nope"}}); err == nil || !strings.Contains(err.Error(), "not declared") {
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
