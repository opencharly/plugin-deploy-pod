package deploypod

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// directVolumesFixture stubs the project's authored mount map and roots the D-STORE-1 stores under
// a temp dir, then resolves what a directly launched pod mounts.
func directVolumesFixture(t *testing.T, authored map[string]spec.Mount, label []spec.VolumeMount, volumeFlag, bind []string) (*directVolumes, error) {
	t.Helper()
	f := newMountResolveFixture(t)
	t.Setenv("CHARLY_DATA_HOME", f.dataHome)
	t.Setenv("CHARLY_RUNTIME_DIR", f.runtimeDir)
	t.Setenv("CHARLY_STATE_HOME", f.stateDir)
	orig := loadProjectMounts
	t.Cleanup(func() { loadProjectMounts = orig })
	loadProjectMounts = func(context.Context, *sdk.Executor, string, string) (map[string]spec.Mount, error) {
		return authored, nil
	}
	meta := &spec.BoxMetadata{Box: "app", Home: "/home/user", Volume: label}
	rt := &kit.ResolvedRuntime{EncryptedStoragePath: filepath.Join(f.dataHome, "enc"), VolumesPath: filepath.Join(f.dataHome, "volumes")}
	return resolveDirectVolumes(context.Background(), nil, nil, nil, "app", "", meta, rt, volumeFlag, bind, nil)
}

// TestResolveDirectVolumes_MapRendersOnTheArgv pins the direct launch: a deployment whose
// volume is its `mount:` map entry mounts it when launched directly, at the realized D-VOL-3 name,
// and the label volume at the same guest path adds no second mount.
func TestResolveDirectVolumes_MapRendersOnTheArgv(t *testing.T) {
	authored := map[string]spec.Mount{"vault": {Path: "/vault"}}
	label := []spec.VolumeMount{{VolumeName: "charly-app-vault", ContainerPath: "/vault"}}
	dv, err := directVolumesFixture(t, authored, label, nil, nil)
	if err != nil {
		t.Fatalf("resolveDirectVolumes: %v", err)
	}
	volumes, binds, args := dv.volumes, dv.bindMounts, dv.mountArgs
	if len(args) != 1 || !strings.Contains(args[0], ":/vault") {
		t.Fatalf("mount args = %v, want one value mounting /vault", args)
	}
	if len(volumes) != 0 || len(binds) != 0 {
		t.Fatalf("label volumes = %v / %v, want none: the map owns /vault", volumes, binds)
	}
}

// TestResolveDirectVolumes_LabelVolumeBesideTheMap keeps a label volume the map does not render.
func TestResolveDirectVolumes_LabelVolumeBesideTheMap(t *testing.T) {
	authored := map[string]spec.Mount{"vault": {Path: "/vault"}}
	label := []spec.VolumeMount{{VolumeName: "charly-app-vault", ContainerPath: "/vault"}, {VolumeName: "charly-app-cache", ContainerPath: "/cache"}}
	dv, err := directVolumesFixture(t, authored, label, nil, nil)
	if err != nil {
		t.Fatalf("resolveDirectVolumes: %v", err)
	}
	volumes, args := dv.volumes, dv.mountArgs
	if len(args) != 1 || len(volumes) != 1 || volumes[0].ContainerPath != "/cache" {
		t.Fatalf("args = %v, label volumes = %v, want the map's /vault and the label's /cache", args, volumes)
	}
}

// TestResolveDirectVolumes_BindFlagPlacesTheMapEntry: --bind is the most specific layer of the
// map entry (DESIGN §14.5), so the entry mounts the operator's directory.
func TestResolveDirectVolumes_BindFlagPlacesTheMapEntry(t *testing.T) {
	src := t.TempDir()
	authored := map[string]spec.Mount{"vault": {Path: "/vault"}}
	dv, err := directVolumesFixture(t, authored, nil, nil, []string{"vault=" + src})
	if err != nil {
		t.Fatalf("resolveDirectVolumes: %v", err)
	}
	args := dv.mountArgs
	if len(args) != 1 || !strings.HasPrefix(args[0], src+":/vault") {
		t.Fatalf("mount args = %v, want one starting %q", args, src+":/vault")
	}
}

// TestResolveDirectVolumes_FlagNamingNoMountRefused: a placement of a volume the deployment does
// not declare is refused by name, never mounted as a label volume.
func TestResolveDirectVolumes_FlagNamingNoMountRefused(t *testing.T) {
	_, err := directVolumesFixture(t, nil, nil, []string{"ghost:bind:/tmp/ghost"}, nil)
	if err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("err = %v, want a refusal naming \"ghost\"", err)
	}
}

// TestDirectVolumes_EncryptedPlaintextMustBeMounted: a shell binds an encrypted entry's plaintext
// directory only while it is mounted; the entry's resolve reports the directory.
func TestDirectVolumes_EncryptedPlaintextMustBeMounted(t *testing.T) {
	authored := map[string]spec.Mount{"vault": {Path: "/vault", Type: "encrypted"}}
	dv, err := directVolumesFixture(t, authored, nil, nil, nil)
	if err != nil {
		t.Fatalf("resolveDirectVolumes: %v", err)
	}
	if len(dv.encryptedDirs) != 1 {
		t.Fatalf("encryptedDirs = %v, want the entry's plaintext directory", dv.encryptedDirs)
	}
	orig := deploykit.IsEncryptedMounted
	t.Cleanup(func() { deploykit.IsEncryptedMounted = orig })
	deploykit.IsEncryptedMounted = func(string) bool { return false }
	if err := dv.verifyEncryptedMounted("app"); err == nil || !strings.Contains(err.Error(), "charly config mount app") {
		t.Fatalf("unmounted plaintext: err = %v, want a refusal naming `charly config mount app`", err)
	}
	deploykit.IsEncryptedMounted = func(string) bool { return true }
	if err := dv.verifyEncryptedMounted("app"); err != nil {
		t.Fatalf("mounted plaintext: err = %v, want none", err)
	}
}
