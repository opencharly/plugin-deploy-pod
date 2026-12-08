package deploypod

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// mountResolveFixture lays out the D-STORE-1 roots a resolve reads under a temp dir.
type mountResolveFixture struct {
	dataHome, runtimeDir, stateDir string
}

func newMountResolveFixture(t *testing.T) mountResolveFixture {
	t.Helper()
	root := t.TempDir()
	return mountResolveFixture{
		dataHome:   filepath.Join(root, "data"),
		runtimeDir: filepath.Join(root, "run"),
		stateDir:   filepath.Join(root, "state"),
	}
}

func (f mountResolveFixture) ctx(mounts map[string]spec.Mount, mps map[string]spec.MountPoint, selinux bool) mountResolveContext {
	return mountResolveContext{
		DeploymentIdentity: "app",
		Mounts:             mounts,
		MountPoints:        mps,
		DataHome:           f.dataHome,
		RuntimeDir:         f.runtimeDir,
		StateDir:           f.stateDir,
		SELinux:            selinux,
	}
}

// TestResolveDeployMounts_RendersRealizedNameAndLabel is the primary behaviour: a map entry
// realizes the node's D-VOL-3 name, renders with the SELinux label the lease mode selects (D-VOL-6,
// `shared` is the schema default so `:z`; an explicit `exclusive` is private `:Z`) and the read-only
// the backing enforces. The assertions are the exact `-v` values the engine and quadlet receive, so
// a wrong realized name, a missing label, or a lost read-only flag turns the test red.
func TestResolveDeployMounts_RendersRealizedNameAndLabel(t *testing.T) {
	f := newMountResolveFixture(t)
	ro := false
	mounts := map[string]spec.Mount{
		"db":      {Path: "/var/lib/db"},                    // implicit inner node, default volume, shared
		"cache":   {Path: "/cache", Writable: &ro},          // read-only
		"logs":    {Path: "/logs", Type: "bind"},            // bind backing -> data dir
		"models":  {Path: "/models", Name: "shared-models"}, // top-level node
		"private": {Path: "/private"},                       // exclusive lease -> private :Z
	}
	mps := map[string]spec.MountPoint{
		"private": {Lease: deploykit.VolumeLeaseExclusive},
		"db":      {Lease: deploykit.VolumeLeaseShared},
	}
	got, err := resolveDeployMounts(context.Background(), f.ctx(mounts, mps, true))
	if err != nil {
		t.Fatalf("resolveDeployMounts(): %v", err)
	}
	defer got.release()

	want := map[string]bool{
		"charly-app--db:/var/lib/db:z":                                true,
		"charly-app--cache:/cache:z,ro":                               true,
		filepath.Join(f.dataHome, "volume", "app--logs") + ":/logs:z": true,
		"charly-shared-models:/models:z":                              true,
		"charly-app--private:/private:Z":                              true,
	}
	for _, arg := range got.args {
		if !want[arg] {
			t.Errorf("unexpected rendered mount %q", arg)
		}
		delete(want, arg)
	}
	if len(want) != 0 {
		t.Fatalf("missing rendered mounts: %v", keysOfBool(want))
	}
	// The bind dir must exist (MkdirAll) so the engine can mount it.
	if st, err := os.Stat(filepath.Join(f.dataHome, "volume", "app--logs")); err != nil || !st.IsDir() {
		t.Errorf("bind data dir was not created: %v", err)
	}
	// A host with SELinux disabled renders no label.
	noLabel, err := resolveDeployMounts(context.Background(), f.ctx(map[string]spec.Mount{"db": {Path: "/var/lib/db"}}, nil, false))
	if err != nil {
		t.Fatalf("resolveDeployMounts(no selinux): %v", err)
	}
	defer noLabel.release()
	if len(noLabel.args) != 1 || noLabel.args[0] != "charly-app--db:/var/lib/db" {
		t.Errorf("no-selinux render = %v, want [charly-app--db:/var/lib/db]", noLabel.args)
	}
}

func keysOfBool(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestResolveDeployMounts_ExclusiveLeaseRefused proves D-VOL-6's lease: two deployments mounting
// the SAME top-level volume exclusively contend, and the second is refused with the SDK's named
// conflict; a reader on that same volume never conflicts; after release the next writer succeeds.
// Without the lease call the second resolve succeeds and the test fails.
func TestResolveDeployMounts_ExclusiveLeaseRefused(t *testing.T) {
	f := newMountResolveFixture(t)
	// A top-level `name:` mount realizes ONE shared volume, so two deployments contend on it; an
	// implicit inner node (no name) would be deployment-private and never conflict.
	mounts := map[string]spec.Mount{"db": {Path: "/var/lib/db", Name: "db"}}
	mps := map[string]spec.MountPoint{"db": {Lease: deploykit.VolumeLeaseExclusive}}

	first, err := resolveDeployMounts(context.Background(), f.ctx(mounts, mps, false))
	if err != nil {
		t.Fatalf("first exclusive lease: %v", err)
	}

	other := f.ctx(mounts, mps, false)
	other.DeploymentIdentity = "other"
	_, err = resolveDeployMounts(context.Background(), other)
	if err == nil {
		t.Fatal("second exclusive lease succeeded, want a refusal")
	}
	var conflict *deploykit.VolumeLeaseConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("error = %v, want *deploykit.VolumeLeaseConflictError", err)
	}
	if conflict.Requester != "other" || conflict.Holder != "app" {
		t.Fatalf("conflict does not name both deployments: requester=%q holder=%q", conflict.Requester, conflict.Holder)
	}

	// A writable:false mount on the same exclusive volume is a reader and conflicts with no one.
	roFalse := false
	readerCtx := f.ctx(map[string]spec.Mount{"db": {Path: "/var/lib/db", Name: "db", Writable: &roFalse}}, mps, false)
	if reader, err := resolveDeployMounts(context.Background(), readerCtx); err != nil {
		t.Fatalf("reader lease on exclusive volume: %v", err)
	} else {
		reader.release()
	}

	first.release()
	if third, err := resolveDeployMounts(context.Background(), other); err != nil {
		t.Fatalf("lease after release: %v", err)
	} else {
		third.release()
	}
}

// TestResolveDeployMounts_PullFillsBindNoClobber proves D-PULL-1/D-VOL-4 for a bind-backed mount:
// a url row fills the volume's data dir, a second resolve never overwrites the filled file, and a
// background command row is awaited before the caller starts the container.
func TestResolveDeployMounts_PullFillsBindNoClobber(t *testing.T) {
	f := newMountResolveFixture(t)
	src := filepath.Join(t.TempDir(), "seed.txt")
	if err := os.WriteFile(src, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	mounts := map[string]spec.Mount{"data": {Path: "/data", Type: "bind"}}
	rows := []spec.Pull{{"url": map[string]any{"url": "file://" + src, "to": "seed.txt"}}}
	mps := map[string]spec.MountPoint{"data": {Pull: rows}}

	got, err := resolveDeployMounts(context.Background(), f.ctx(mounts, mps, false))
	if err != nil {
		t.Fatalf("resolve with pull: %v", err)
	}
	if err := got.waitPulls(context.Background()); err != nil {
		t.Fatalf("waitPulls: %v", err)
	}
	got.release()
	filled := filepath.Join(f.dataHome, "volume", "app--data", "seed.txt")
	if b, err := os.ReadFile(filled); err != nil || string(b) != "payload" {
		t.Fatalf("pull did not fill %s: content=%q err=%v", filled, b, err)
	}

	// No-clobber: change the source and re-resolve; the filled file must survive.
	if err := os.WriteFile(src, []byte("CHANGED"), 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := resolveDeployMounts(context.Background(), f.ctx(mounts, mps, false))
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if err := again.waitPulls(context.Background()); err != nil {
		t.Fatalf("second waitPulls: %v", err)
	}
	again.release()
	if b, _ := os.ReadFile(filled); string(b) != "payload" {
		t.Fatalf("no-clobber broken: content=%q want payload", b)
	}
}

// TestResolveDeployMounts_PullBackgroundAwaited proves a background command row runs after the
// volume exists and that waitPulls blocks until it completes — the caller must not start the
// container on a half-filled volume.
func TestResolveDeployMounts_PullBackgroundAwaited(t *testing.T) {
	f := newMountResolveFixture(t)
	marker := filepath.Join(f.dataHome, "volume", "app--data", "bg-done")
	rows := []spec.Pull{{"command": map[string]any{
		"command":    "sh -c 'echo bg > " + marker + "'",
		"guard":      map[string]any{"creates": "/data/bg-done"},
		"background": true,
		"timeout":    "10s",
	}}}
	rc := f.ctx(map[string]spec.Mount{"data": {Path: "/data", Type: "bind"}}, map[string]spec.MountPoint{"data": {Pull: rows}}, false)
	rc.PullEnv.RunCommand = testShell
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolve background pull: %v", err)
	}
	if err := got.waitPulls(context.Background()); err != nil {
		t.Fatalf("waitPulls: %v", err)
	}
	got.release()
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("background fill did not complete before waitPulls returned: %v", err)
	}
}

// TestResolveDeployMounts_PullRefusedOnNamed proves a pull on a backing the plugin cannot fill
// host-side is refused LOUDLY, never a silent no-op.
func TestResolveDeployMounts_PullRefusedOnNamed(t *testing.T) {
	f := newMountResolveFixture(t)
	rows := []spec.Pull{{"url": map[string]any{"url": "file:///nowhere", "to": "x"}}}
	for name, mount := range map[string]spec.Mount{
		"named":     {Path: "/data"},
		"encrypted": {Path: "/secret", Type: "encrypted"},
	} {
		_, err := resolveDeployMounts(context.Background(), f.ctx(map[string]spec.Mount{"data": mount}, map[string]spec.MountPoint{"data": {Pull: rows}}, false))
		if err == nil {
			t.Errorf("%s: pull resolved with no error, want a loud refusal", name)
		}
	}
}

// TestResolveDeployMounts_EncryptedRefused proves an encrypted-backed mount (whose cipher the new
// surface does not mount yet) is refused rather than rendered as an unmounted plaintext dir.
func TestResolveDeployMounts_EncryptedRefused(t *testing.T) {
	f := newMountResolveFixture(t)
	_, err := resolveDeployMounts(context.Background(), f.ctx(map[string]spec.Mount{"s": {Path: "/s", Type: "encrypted"}}, nil, false))
	if err == nil {
		t.Fatal("encrypted mount resolved with no error, want a refusal")
	}
}

// TestResolveDeployMounts_UnknownBackingRefused proves the backing word is validated by the one
// D-VOL-3 mapping.
func TestResolveDeployMounts_UnknownBackingRefused(t *testing.T) {
	f := newMountResolveFixture(t)
	_, err := resolveDeployMounts(context.Background(), f.ctx(map[string]spec.Mount{"x": {Path: "/x", Type: "nope"}}, nil, false))
	if err == nil {
		t.Fatal("unknown backing resolved, want an error")
	}
}

func TestDeploymentVolumeIdentity(t *testing.T) {
	for _, tc := range []struct{ box, instance, want string }{
		{"app", "", "app"},
		{"app", "inst", "app.inst"},
		{"charly.check-docs", "", "charly.check-docs"},
	} {
		if got := deploymentVolumeIdentity(tc.box, tc.instance); got != tc.want {
			t.Errorf("deploymentVolumeIdentity(%q,%q)=%q want %q", tc.box, tc.instance, got, tc.want)
		}
	}
}

func TestEffectiveLeaseMode(t *testing.T) {
	if got := effectiveLeaseMode(""); got != deploykit.VolumeLeaseShared {
		t.Errorf("empty lease = %q, want shared", got)
	}
	if got := effectiveLeaseMode(deploykit.VolumeLeaseExclusive); got != deploykit.VolumeLeaseExclusive {
		t.Errorf("exclusive lease = %q", got)
	}
	if got := effectiveLeaseMode("bogus"); got != deploykit.VolumeLeaseShared {
		t.Errorf("unknown lease = %q, want the shared default", got)
	}
}

func TestExpandHostPath(t *testing.T) {
	home, _ := os.UserHomeDir()
	t.Setenv("SPIKE_ROOT", "/srv/x")
	for _, tc := range []struct{ in, want string }{
		{"/abs/path", "/abs/path"},
		{"~/data", filepath.Join(home, "data")},
		{"~", home},
		{"$SPIKE_ROOT/db", "/srv/x/db"},
	} {
		got, err := expandHostPath(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("expandHostPath(%q)=%q,%v want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := expandHostPath(""); err == nil {
		t.Error("expandHostPath(\"\") should error")
	}
}

// testShell is a PullEnv.RunCommand for command-arm tests.
func testShell(ctx context.Context, command, _ string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
		err = nil
	}
	return out.String(), "", code, err
}
