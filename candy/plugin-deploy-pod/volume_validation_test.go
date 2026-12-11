package deploypod

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// TestResolveDeployVolumeBacking_RejectsInvalidPlacements: the plugin's ONE resolver seam rejects
// an undeclared placement; a valid placement resolves, and a bind without host takes its derived path.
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
	if _, binds, err := resolveDeployVolumeBacking("app", "app", "", label, []spec.DeployVolume{{Name: "data", Type: "bind"}}, "/enc", "/vols"); err != nil {
		t.Errorf("bind without host rejected: %v", err)
	} else if len(binds) != 1 || binds[0].HostPath != "/vols/app/data" {
		t.Errorf("hostless bind = %+v, want the derived path /vols/app/data", binds)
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

// TestCreateDerivedBindDirs: a bind without host gets its derived directory, a bind with a host
// is left untouched, and an unwritable root is an error naming the volume.
func TestCreateDerivedBindDirs(t *testing.T) {
	root := t.TempDir()
	own := filepath.Join(t.TempDir(), "own")
	dvs := []spec.DeployVolume{{Name: "derived", Type: "bind"}, {Name: "mine", Type: "bind", Host: own}}
	binds := []deploykit.ResolvedBindMount{{Name: "derived", HostPath: filepath.Join(root, "app", "derived")}, {Name: "mine", HostPath: own}}
	if err := createDerivedBindDirs(dvs, binds); err != nil {
		t.Fatalf("createDerivedBindDirs: %v", err)
	}
	if fi, err := os.Stat(binds[0].HostPath); err != nil || !fi.IsDir() {
		t.Errorf("derived dir = %v, %v; want a directory", fi, err)
	}
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Errorf("a bind with a host was created: stat err = %v", err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bad := []deploykit.ResolvedBindMount{{Name: "derived", HostPath: filepath.Join(file, "sub")}}
	if err := createDerivedBindDirs(dvs[:1], bad); err == nil || !strings.Contains(err.Error(), `volume "derived"`) {
		t.Errorf("unwritable root = %v, want an error naming the volume", err)
	}
}
