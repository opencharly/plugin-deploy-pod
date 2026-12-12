package deploypod

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// Only an exclusive writable mount is held: a shared one and a reader take no holder. A
// render-only regeneration takes no lease and still names the files.
func TestResolveDeployMounts_LeaseLocksOfExclusiveWriters(t *testing.T) {
	f := newMountResolveFixture(t)
	ro := false
	rc := f.ctx(map[string]spec.Mount{
		"db":     {Path: "/db", Type: "bind"},
		"models": {Path: "/models", Type: "bind"},
		"seen":   {Path: "/seen", Type: "bind", Writable: &ro},
	}, map[string]spec.MountPoint{"models": {Lease: deploykit.VolumeLeaseShared}}, false)
	rc.RenderOnly = true
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := []string{deploykit.VolumeLeasePath(f.stateDir, "app--db")}
	if !slices.Equal(got.leaseLocks, want) {
		t.Fatalf("leaseLocks = %v, want %v", got.leaseLocks, want)
	}
}

func TestWriteLeaseUnit_WrittenWithLocksAndRemovedWithout(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := deploykit.QuadletConfig{BoxName: "app", LeaseLocks: []string{"/state/volume/a.lease"}}
	path, err := writeLeaseUnit(cfg)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || filepath.Base(path) != "charly-app-lease.service" || !strings.Contains(string(b), "/state/volume/a.lease") {
		t.Fatalf("holder unit %s: %v\n%s", path, err, b)
	}
	cfg.LeaseLocks = nil
	if p, err := writeLeaseUnit(cfg); err != nil || p != "" {
		t.Fatalf("a config without locks: %q %v", p, err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the holder unit outlived its locks")
	}
}

func TestLeasedRun(t *testing.T) {
	run := []string{"podman", "run", "-d", "img"}
	if got := leasedRun("app", "", nil, "podman", run); !slices.Equal(got, run) {
		t.Fatalf("a deployment with no exclusive volume is wrapped: %v", got)
	}
	got := leasedRun("app", "", []string{"/l"}, "podman", run)
	if got[0] != "flock" || !slices.Equal(got[len(got)-len(run):], run) || !slices.Contains(got, "charly-app") {
		t.Fatalf("leased run = %v", got)
	}
}
