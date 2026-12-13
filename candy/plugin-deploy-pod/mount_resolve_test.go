package deploypod

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/opencharly/sdk"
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
// realizes the node's D-VOL-3 name, renders with the SELinux label the lease mode selects (D-VOL-6:
// `exclusive`, the schema default, is private `:Z`; a declared `shared` is `:z`), stores it at the
// default `bind` backing unless the mount names another (D-VOL-3), and the read-only
// the backing enforces. The assertions are the exact `-v` values the engine and quadlet receive, so
// a wrong realized name, a missing label, or a lost read-only flag turns the test red.
func TestResolveDeployMounts_RendersRealizedNameAndLabel(t *testing.T) {
	f := newMountResolveFixture(t)
	ro := false
	mounts := map[string]spec.Mount{
		"db":      {Path: "/var/lib/db"},                    // implicit inner node, default bind, shared lease
		"cache":   {Path: "/cache", Writable: &ro},          // read-only, default exclusive lease
		"logs":    {Path: "/logs", Type: "bind"},            // bind backing -> data dir
		"models":  {Path: "/models", Name: "shared-models"}, // generated top-level node, default bind
		"private": {Path: "/private", Type: "volume"},       // engine volume, exclusive lease -> :Z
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
		filepath.Join(f.dataHome, "volume", "app--db") + ":/var/lib/db:z":   true,
		filepath.Join(f.dataHome, "volume", "app--cache") + ":/cache:Z,ro":  true,
		filepath.Join(f.dataHome, "volume", "app--logs") + ":/logs:Z":       true,
		filepath.Join(f.dataHome, "volume", "shared-models") + ":/models:Z": true,
		"charly-app--private:/private:Z":                                    true,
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
	if want := filepath.Join(f.dataHome, "volume", "app--db") + ":/var/lib/db"; len(noLabel.args) != 1 || noLabel.args[0] != want {
		t.Errorf("no-selinux render = %v, want [%s]", noLabel.args, want)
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
	rows := []spec.Pull{{"url": "file://" + src, "to": "seed.txt"}}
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
	rows := []spec.Pull{{
		"command":    "sh -c 'echo bg > " + marker + "'",
		"guard":      map[string]any{"creates": "/data/bg-done"},
		"background": true,
		"timeout":    "10s",
	}}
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

// TestResolveDeployMounts_PullOnNamed proves a named volume's pull writes through the engine
// volume environment, after the box's content was filled into the volume — also for a reader,
// since a pull would otherwise leave the volume non-empty before the engine copies.
func TestResolveDeployMounts_PullOnNamed(t *testing.T) {
	f := newMountResolveFixture(t)
	fills := recordSeeds(t)
	staging := t.TempDir()
	var filled deploykit.EngineVolume
	prev := engineVolumePullEnv
	t.Cleanup(func() { engineVolumePullEnv = prev })
	engineVolumePullEnv = func(env deploykit.PullEnv, v deploykit.EngineVolume) deploykit.PullEnv {
		filled, env.VolumeRoot = v, staging
		return env
	}
	src := filepath.Join(t.TempDir(), "weights")
	if err := os.WriteFile(src, []byte("w"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc := seedCtx(f, map[string]spec.Mount{"data": {Path: "/data", Type: "volume"}})
	rc.MountPoints = map[string]spec.MountPoint{"data": {Pull: []spec.Pull{{"url": "file://" + src, "to": "weights"}}}}
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolveDeployMounts: %v", err)
	}
	defer got.release()
	if len(fills.fills) != 1 || fills.fills[0].BoxPath != "/data" || fills.fills[0].Dest != filled.Name {
		t.Errorf("fills = %v, want the box's /data copied into volume %q first", fills.fills, filled.Name)
	}
	if filled.ImageRef != rc.Seed.ImageRef {
		t.Errorf("volume = %+v, want it written with the box image %q", filled, rc.Seed.ImageRef)
	}
	if _, err := os.Stat(filepath.Join(staging, "weights")); err != nil {
		t.Errorf("the pull did not write the volume environment's root: %v", err)
	}
}

// TestResolveDeployMounts_CommandPullRefusedOnNamed proves a command row, which runs on the host,
// is refused on a volume the host cannot write.
func TestResolveDeployMounts_CommandPullRefusedOnNamed(t *testing.T) {
	f := newMountResolveFixture(t)
	recordSeeds(t)
	rc := seedCtx(f, map[string]spec.Mount{"data": {Path: "/data", Type: "volume"}})
	rc.MountPoints = map[string]spec.MountPoint{"data": {Pull: []spec.Pull{{"command": "fetch", "guard": map[string]any{"creates": "/data/done"}}}}}
	_, err := resolveDeployMounts(context.Background(), rc)
	if err == nil || !strings.Contains(err.Error(), "cannot write a named engine volume") {
		t.Errorf("err = %v, want the refusal of the command row", err)
	}
}

// TestResolveDeployMounts_EncryptedPullWaitsForTheMount proves an encrypted mount's pull writes
// nothing while the mounts resolve — the plaintext is not mounted yet — and fills once the caller
// has mounted it.
func TestResolveDeployMounts_EncryptedPullWaitsForTheMount(t *testing.T) {
	f := newMountResolveFixture(t)
	src := filepath.Join(t.TempDir(), "weights")
	if err := os.WriteFile(src, []byte("w"), 0o644); err != nil {
		t.Fatal(err)
	}
	rows := []spec.Pull{{"url": "file://" + src, "to": "weights"}}
	got, err := resolveDeployMounts(context.Background(), f.ctx(map[string]spec.Mount{"s": {Path: "/s", Type: "encrypted"}}, map[string]spec.MountPoint{"s": {Pull: rows}}, false))
	if err != nil {
		t.Fatalf("resolveDeployMounts: %v", err)
	}
	defer got.release()
	if len(got.encryptedDirs) != 1 {
		t.Fatalf("encryptedDirs = %q, want one", got.encryptedDirs)
	}
	dest := filepath.Join(got.encryptedDirs[0], "weights")
	if _, err := os.Stat(dest); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat %s at resolve = %v, want nothing written before the mount", dest, err)
	}
	if err := got.fillEncrypted(context.Background()); err != nil {
		t.Fatalf("fillEncrypted: %v", err)
	}
	if b, err := os.ReadFile(dest); err != nil || string(b) != "w" {
		t.Fatalf("read %s = %q, %v; want the pulled file", dest, b, err)
	}
}

// TestResolveDeployMounts_EncryptedPullReportsItsBackgroundRows proves the fill waits for a
// background row: its failure is the fill's failure, so no unmount or start runs ahead of it.
func TestResolveDeployMounts_EncryptedPullReportsItsBackgroundRows(t *testing.T) {
	f := newMountResolveFixture(t)
	rc := f.ctx(map[string]spec.Mount{"s": {Path: "/s", Type: "encrypted"}}, map[string]spec.MountPoint{"s": {Pull: []spec.Pull{
		{"command": "fetch", "guard": map[string]any{"creates": "/s/done"}, "background": true},
	}}}, false)
	rc.PullEnv.RunCommand = func(context.Context, string, string) (string, string, int, error) {
		return "", "no such model", 3, nil
	}
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolveDeployMounts: %v", err)
	}
	defer got.release()
	if err := got.fillEncrypted(context.Background()); err == nil || !strings.Contains(err.Error(), "no such model") {
		t.Fatalf("fillEncrypted = %v, want the background row's failure", err)
	}
}

// TestResolveDeployMounts_EncryptedRendersPlainDir proves an encrypted-backed mount renders its
// plaintext directory under the runtime root, creates nothing there (the cipher mount does), and
// is reported so the unit mounts the cipher before start.
func TestResolveDeployMounts_EncryptedRendersPlainDir(t *testing.T) {
	f := newMountResolveFixture(t)
	rc := f.ctx(map[string]spec.Mount{"s": {Path: "/s", Type: "encrypted"}}, nil, false)
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolveDeployMounts: %v", err)
	}
	defer got.release()
	if len(got.encryptedDirs) != 1 || !strings.HasPrefix(got.encryptedDirs[0], rc.RuntimeDir) {
		t.Errorf("encryptedDirs = %q, want the one plaintext dir under %s", got.encryptedDirs, rc.RuntimeDir)
	}
	if len(got.args) != 1 || !strings.HasPrefix(got.args[0], rc.RuntimeDir) || !strings.Contains(got.args[0], ":/s") {
		t.Errorf("args = %q, want the plaintext dir under %s at /s", got.args, rc.RuntimeDir)
	}
}

// TestResolveDeployMounts_RenderOnly proves the regeneration mode: the unit text (the rendered
// values and the encrypted directories) is the same as a start's, while no lease is taken (an
// exclusive holder elsewhere does not refuse it), no fill starts and no bind source is created.
func TestResolveDeployMounts_RenderOnly(t *testing.T) {
	f := newMountResolveFixture(t)
	mounts := map[string]spec.Mount{
		"db":    {Path: "/var/lib/db", Name: "db"},
		"vault": {Path: "/vault", Type: "encrypted"},
		"dir":   {Path: "/dir", Type: "bind"},
	}
	mps := map[string]spec.MountPoint{"db": {Lease: deploykit.VolumeLeaseExclusive}}

	holder, err := resolveDeployMounts(context.Background(), f.ctx(map[string]spec.Mount{"db": mounts["db"]}, mps, false))
	if err != nil {
		t.Fatalf("holder lease: %v", err)
	}
	defer holder.release()

	full := f.ctx(mounts, mps, false)
	full.DeploymentIdentity = "other"
	if _, err := resolveDeployMounts(context.Background(), full); err == nil {
		t.Fatal("a start of a second deployment on the exclusive volume succeeded, want the lease conflict")
	}

	render := full
	render.RenderOnly = true
	got, err := resolveDeployMounts(context.Background(), render)
	if err != nil {
		t.Fatalf("render-only resolve: %v", err)
	}
	if len(got.args) != 3 {
		t.Errorf("args = %q, want the three rendered values", got.args)
	}
	if len(got.encryptedDirs) != 1 || !strings.HasPrefix(got.encryptedDirs[0], f.runtimeDir) {
		t.Errorf("encryptedDirs = %q, want the one plaintext dir under %s", got.encryptedDirs, f.runtimeDir)
	}
	if len(got.leases) != 0 || len(got.pulls) != 0 {
		t.Errorf("render-only held %d lease(s) and %d fill(s), want none", len(got.leases), len(got.pulls))
	}
	if _, err := os.Stat(filepath.Join(f.dataHome, "volume", "other--dir")); !os.IsNotExist(err) {
		t.Errorf("render-only created the bind source (stat err = %v), want no directory", err)
	}
}

func TestWithoutRendered(t *testing.T) {
	d := &deployMounts{
		args:         []string{"/run/vol/app--vault:/vault2", "/data/app--db:/db:Z"},
		ownedSources: []string{"charly-app--vault", "/data/volume/app--vault", "/run/vol/app--vault", "charly-app--db", "/data/app--db", "/run/vol/app--db"},
	}
	cases := []struct {
		name   string
		stored []string
		want   []string
	}{
		{"keeps what the map did not render", []string{"/a:/a", "/c:/c"}, []string{"/a:/a", "/c:/c"}},
		{"drops a rendered value", []string{"/a:/a", "/data/app--db:/db:Z"}, []string{"/a:/a"}},
		{"drops a stale guest path of the same source", []string{"/run/vol/app--vault:/vault", "/a:/a"}, []string{"/a:/a"}},
		{"drops a stale source at the same guest path", []string{"/old/bind/vault:/vault2", "/a:/a"}, []string{"/a:/a"}},
		{"drops a stale engine volume of a changed backing and guest path", []string{"charly-app--vault:/vault", "/a:/a"}, []string{"/a:/a"}},
		{"drops a stale data directory of a changed backing and guest path", []string{"/data/volume/app--vault:/vault", "/a:/a"}, []string{"/a:/a"}},
		{"only rendered values leave nil", []string{"/data/app--db:/db:Z"}, nil},
	}
	for _, c := range cases {
		if got := withoutRendered(c.stored, d); !slices.Equal(got, c.want) {
			t.Errorf("%s: withoutRendered(%q) = %q, want %q", c.name, c.stored, got, c.want)
		}
	}
	if got := withoutRendered([]string{"/a:/a"}, nil); !slices.Equal(got, []string{"/a:/a"}) {
		t.Errorf("withoutRendered with no resolved map = %q, want the stored mounts unchanged", got)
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

func TestEffectiveLeaseMode(t *testing.T) {
	if got := effectiveLeaseMode(""); got != deploykit.VolumeLeaseExclusive {
		t.Errorf("empty lease = %q, want the schema default exclusive", got)
	}
	if got := effectiveLeaseMode(deploykit.VolumeLeaseExclusive); got != deploykit.VolumeLeaseExclusive {
		t.Errorf("exclusive lease = %q", got)
	}
	if got := effectiveLeaseMode(deploykit.VolumeLeaseShared); got != deploykit.VolumeLeaseShared {
		t.Errorf("shared lease = %q, want shared", got)
	}
	if got := effectiveLeaseMode("bogus"); got != deploykit.VolumeLeaseExclusive {
		t.Errorf("unknown lease = %q, want the schema default exclusive", got)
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

// mountView is a resolved candy view whose `volumes` body declares the given mount points, the
// shape the host's resolved-project envelope carries for every candy.
func mountView(t *testing.T, name string, mounts map[string]spec.ResolvedCandyMount, included ...spec.CandyRef) spec.CandyView {
	t.Helper()
	body, err := json.Marshal(mounts)
	if err != nil {
		t.Fatal(err)
	}
	return spec.CandyView{Name: name, Volumes: body, IncludedCandy: included}
}

// stubResolvedProject makes resolvedProjectFor return rp for the rest of the test, so the config
// path reads the box chain's mount points from a fixed envelope instead of asking a host.
func stubResolvedProject(t *testing.T, rp *spec.ResolvedProject) {
	t.Helper()
	orig := resolvedProjectFor
	t.Cleanup(func() { resolvedProjectFor = orig })
	resolvedProjectFor = func(context.Context, *sdk.Executor, string) (*spec.ResolvedProject, error) { return rp, nil }
}

// TestBoxMountPoints_OutermostWins proves the box-chain mount-point collection: the outermost box's
// candy mount point wins over a base box's, a mount point only the base declares is still
// collected, and an unwritten lease takes #MountPoint's default. Reading the wrong box, or
// last-wins instead of first-wins, turns the test red.
func TestBoxMountPoints_OutermostWins(t *testing.T) {
	rp := &spec.ResolvedProject{
		Boxes: map[string]spec.ResolvedBoxView{
			"outer": {Name: "outer", Candy: []string{"outer-candy"}, Base: "base"},
			"base":  {Name: "base", Candy: []string{"base-candy"}},
		},
		Candies: map[string]spec.CandyView{
			"outer-candy": mountView(t, "outer-candy", map[string]spec.ResolvedCandyMount{
				"shared": {Path: "/outer", Lease: deploykit.VolumeLeaseExclusive},
			}),
			"base-candy": mountView(t, "base-candy", map[string]spec.ResolvedCandyMount{
				"shared":    {Path: "/base", Lease: deploykit.VolumeLeaseShared},
				"only-base": {Path: "/ob"},
			}),
		},
	}
	got := boxMountPoints(rp, "outer")
	if got["shared"].Lease != deploykit.VolumeLeaseExclusive || got["shared"].Path != "/outer" {
		t.Errorf("shared = %+v, want the outermost box's /outer, exclusive", got["shared"])
	}
	if got["only-base"].Path != "/ob" || got["only-base"].Lease != deploykit.DefaultVolumeLease {
		t.Errorf("only-base = %+v, want the base box's /ob with the default lease", got["only-base"])
	}
	if absent := boxMountPoints(rp, "absent"); len(absent) != 0 {
		t.Errorf("boxMountPoints(absent) = %v, want empty", absent)
	}
	if none := boxMountPoints(nil, "outer"); len(none) != 0 {
		t.Errorf("boxMountPoints(nil envelope) = %v, want empty", none)
	}
}

// TestBoxMountPoints_ReadsARemotelyComposedCandy proves the case the authored-file reader missed
// (opencharly/plugin-deploy-pod#158): a candy the box composes by a remote reference is keyed in the
// envelope by that reference and has no body in the project file, yet its mount point and lease
// reach the resolver. A candy it includes contributes too, and the walk ends at an external base.
func TestBoxMountPoints_ReadsARemotelyComposedCandy(t *testing.T) {
	const remote = "github.com/opencharly/layer-strata/candy/strata"
	rp := &spec.ResolvedProject{
		Boxes: map[string]spec.ResolvedBoxView{
			// The envelope marks the box whose OWN base is an external image, as `box inspect` shows for
			// a box based on docker.io/library/fedora:43; a same-named entry is never walked to.
			"strata":                       {Name: "strata", Candy: []string{remote}, Base: "docker.io/cachyos/cachyos-v3", IsExternalBase: true},
			"docker.io/cachyos/cachyos-v3": {Name: "docker.io/cachyos/cachyos-v3", Candy: []string{"never-read"}},
		},
		Candies: map[string]spec.CandyView{
			remote: mountView(t, remote, map[string]spec.ResolvedCandyMount{
				"strata-data": {Path: "/data", Lease: deploykit.VolumeLeaseShared},
			}, "included"),
			"included":   mountView(t, "included", map[string]spec.ResolvedCandyMount{"cache": {Path: "~/.cache"}}),
			"never-read": mountView(t, "never-read", map[string]spec.ResolvedCandyMount{"leak": {Path: "/leak"}}),
		},
	}
	got := boxMountPoints(rp, "strata")
	if got["strata-data"].Path != "/data" || got["strata-data"].Lease != deploykit.VolumeLeaseShared {
		t.Errorf("strata-data = %+v, want /data with the candy's shared lease", got["strata-data"])
	}
	if got["cache"].Path != "~/.cache" {
		t.Errorf("cache = %+v, want the included candy's mount point", got["cache"])
	}
	if _, leaked := got["leak"]; leaked {
		t.Error("the walk read past an external base")
	}
}

// TestResolveDeployMountsForConfig_WiresProjectBoxPointsAndRoots proves the production glue: it
// feeds the project mount map (stubbed), the box chain's mount points (a real unified file) and the
// D-STORE-1 roots into the resolver. Three host-independent facts prove the wiring:
//   - the rendered source is the D-VOL-3 data dir of the deployment's own identity
//     (`<dataHome>/volume/outer--data`), so deploykit.DeploymentVolumeIdentity and the real roots are used;
//   - the box mount point's `exclusive` lease is taken, so a SECOND resolve contends and is refused
//     with the SDK's named conflict (a default `shared` lease would never contend);
//   - the box mount point's `pull:` fills the volume, so the mount-point rows reach the resolver.
//
// The SELinux label is host state (absent when SELinux is off), so it is not asserted here; the
// render test covers it on both answers.
func TestResolveDeployMountsForConfig_WiresProjectBoxPointsAndRoots(t *testing.T) {
	f := newMountResolveFixture(t)
	t.Setenv("CHARLY_DATA_HOME", f.dataHome)
	t.Setenv("CHARLY_RUNTIME_DIR", f.runtimeDir)
	t.Setenv("CHARLY_STATE_HOME", f.stateDir)

	uf := &spec.UnifiedFile{Candy: map[string]json.RawMessage{}}
	uf.SetBox("outer", spec.BoxConfig{Candy: []string{"outer-candy"}})
	src := filepath.Join(t.TempDir(), "seed.txt")
	if err := os.WriteFile(src, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	rp := &spec.ResolvedProject{
		Boxes: map[string]spec.ResolvedBoxView{"outer": {Name: "outer", Candy: []string{"outer-candy"}}},
		Candies: map[string]spec.CandyView{"outer-candy": mountView(t, "outer-candy", map[string]spec.ResolvedCandyMount{
			"data": {Path: "/data", Lease: deploykit.VolumeLeaseExclusive,
				Pull: []spec.Pull{{"url": "file://" + src, "to": "seed.txt"}}},
		})},
	}
	stubResolvedProject(t, rp)

	orig := loadProjectMounts
	t.Cleanup(func() { loadProjectMounts = orig })
	mountStub := func(context.Context, *sdk.Executor, string, string) (map[string]spec.Mount, error) {
		// A top-level `name:` mount: one volume two deployments can contend on a lease for.
		return map[string]spec.Mount{"data": {Path: "/data", Type: "bind", Name: "data"}}, nil
	}
	loadProjectMounts = mountStub

	got, err := resolveDeployMountsForConfig(context.Background(), nil, nil, uf, "outer", "", "", false, nil, nil)
	if err != nil {
		t.Fatalf("resolveDeployMountsForConfig(): %v", err)
	}
	defer got.release()
	if err := got.waitPulls(context.Background()); err != nil {
		t.Fatalf("waitPulls: %v", err)
	}

	wantPrefix := filepath.Join(f.dataHome, "volume", "data") + ":/data"
	if len(got.args) != 1 || !strings.HasPrefix(got.args[0], wantPrefix) {
		t.Fatalf("args = %v, want one starting %q (realized name + real D-VOL-3 data root)", got.args, wantPrefix)
	}
	if b, err := os.ReadFile(filepath.Join(f.dataHome, "volume", "data", "seed.txt")); err != nil || string(b) != "payload" {
		t.Fatalf("the box mount point's pull did not fill the volume: content=%q err=%v", b, err)
	}

	// The exclusive lease from the box mount point is held: a second deployment mounting the same
	// named volume contending on it is refused with the SDK's named conflict.
	_, err = resolveDeployMountsForConfig(context.Background(), nil, nil, uf, "outer", "other", "", false, nil, nil)
	if err == nil {
		t.Fatal("a second deployment's resolve of the exclusive volume succeeded, want a refusal")
	}
	var conflict *deploykit.VolumeLeaseConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("second resolve error = %v, want *deploykit.VolumeLeaseConflictError", err)
	}
}

// TestResolveDeployMounts_ExpandsGuestHomePath pins DESIGN D-SCH-7 on the deploy surface: a
// mount whose guest path comes from a candy mount point authored `~/…` is relative to the home
// of the box's user, and must be rendered at that home — never passed to the engine as a
// relative path. The box user's home is the image's ai.opencharly.home (meta.Home).
func TestResolveDeployMounts_ExpandsGuestHomePath(t *testing.T) {
	f := newMountResolveFixture(t)
	mps := map[string]spec.MountPoint{"models": {Path: "~/.ollama"}}
	rc := f.ctx(map[string]spec.Mount{
		"models": {Type: "bind", Host: "~/.cache/charly/models"},
	}, mps, false)
	rc.Home = "/home/user"
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolveDeployMounts(): %v", err)
	}
	defer got.release()
	if len(got.args) != 1 {
		t.Fatalf("args = %v, want one mount", got.args)
	}
	if !strings.HasSuffix(got.args[0], ":/home/user/.ollama") {
		t.Fatalf("rendered mount = %q, want the guest `~/` resolved to /home/user/.ollama (D-SCH-7)", got.args[0])
	}
	// No known home: a `~/` guest path is refused, never rendered relative.
	rc.Home = ""
	if _, err := resolveDeployMounts(context.Background(), rc); err == nil {
		t.Fatal("a `~/` guest path with no known home resolved; want a refusal")
	}
}

// TestDeployBoxProject_ReadsAnImportedBox proves a namespaced image is read from the envelope that
// holds it: the local document's when the project does not, the project's when it does, and the
// local document is not read for a registry reference. With the local lookup removed the imported
// box declares no mount point.
func TestDeployBoxProject_ReadsAnImportedBox(t *testing.T) {
	boxes := func(name string) *spec.ResolvedProject {
		return &spec.ResolvedProject{Boxes: map[string]spec.ResolvedBoxView{name: {Name: name}}}
	}
	imported, own := boxes("repo.app"), boxes("app")
	stubResolvedProject(t, own)
	orig := resolvedProjectAt
	t.Cleanup(func() { resolvedProjectAt = orig })
	reads := 0
	resolvedProjectAt = func(context.Context, *sdk.Executor, string) (*spec.ResolvedProject, error) {
		reads++
		return imported, nil
	}
	uf := &spec.UnifiedFile{}
	for _, tc := range []struct {
		image, base string
		rp          *spec.ResolvedProject
		reads       int
	}{
		{image: "repo.app", base: "repo.app", rp: imported, reads: 1},
		{image: "quay.io/fedora/fedora:43", base: "d", rp: own},
		{image: "localhost/app:2026.347.0001", base: "d", rp: own},
	} {
		reads = 0
		dc := &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{"d": {Image: tc.image}}}
		rp, base, err := deployBoxProject(context.Background(), nil, dc, uf, "d", "")
		if err != nil {
			t.Fatalf("%s: %v", tc.image, err)
		}
		if rp != tc.rp || base != tc.base || reads != tc.reads {
			t.Errorf("%s: base %q, local reads %d, envelope %v; want %q, %d, %v", tc.image, base, reads, rp.Boxes, tc.base, tc.reads, tc.rp.Boxes)
		}
	}
	stubResolvedProject(t, imported)
	reads = 0
	dc := &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{"d": {Image: "repo.app"}}}
	if rp, base, err := deployBoxProject(context.Background(), nil, dc, uf, "d", ""); err != nil || rp != imported || base != "repo.app" || reads != 0 {
		t.Errorf("a box the project holds: base %q, local reads %d, err %v", base, reads, err)
	}
}
