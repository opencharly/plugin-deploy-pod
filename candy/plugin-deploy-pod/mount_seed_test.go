package deploypod

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/opencharly/spec/spec"
)

// seedRecorder replaces the sdk's copy of a box's content: it records each call and, like the real
// copy, leaves content in the source so a later resolve finds the volume started.
type seedRecorder struct {
	calls [][2]string // {guest path, source}
}

func recordSeeds(t *testing.T) *seedRecorder {
	t.Helper()
	r := &seedRecorder{}
	orig := seedBoxPath
	t.Cleanup(func() { seedBoxPath = orig })
	seedBoxPath = func(_, _ string, _ *spec.BoxMetadata, guestPath, source string) error {
		r.calls = append(r.calls, [2]string{guestPath, source})
		return os.WriteFile(filepath.Join(source, "from-box"), []byte("box"), 0o644)
	}
	return r
}

func seedCtx(f mountResolveFixture, mounts map[string]spec.Mount) mountResolveContext {
	rc := f.ctx(mounts, nil, false)
	rc.Seed = &boxSeed{Engine: "podman", ImageRef: "example.invalid/box:1", Meta: &spec.BoxMetadata{UID: 1000, GID: 1000}}
	return rc
}

// D-VOL-7: an empty bind volume starts as the box's content at the mount's guest path, once.
func TestResolveDeployMounts_BindSourceStartsAsBoxContent(t *testing.T) {
	f := newMountResolveFixture(t)
	r := recordSeeds(t)
	rc := seedCtx(f, map[string]spec.Mount{"data": {Path: "/etc/skel", Type: "bind"}})
	for i := 0; i < 2; i++ {
		got, err := resolveDeployMounts(context.Background(), rc)
		if err != nil {
			t.Fatalf("resolve %d: %v", i, err)
		}
		got.release()
	}
	src := filepath.Join(f.dataHome, "volume", "app--data")
	if len(r.calls) != 1 || r.calls[0] != [2]string{"/etc/skel", src} {
		t.Fatalf("seed calls = %v, want one copy of /etc/skel into %s (the second resolve finds it filled)", r.calls, src)
	}
}

// A bind source that already holds anything is the operator's: nothing lands beside it.
func TestResolveDeployMounts_PopulatedBindSourceUntouched(t *testing.T) {
	f := newMountResolveFixture(t)
	r := recordSeeds(t)
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "mine"), []byte("operator"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc := seedCtx(f, map[string]spec.Mount{"data": {Path: "/etc/skel", Type: "bind", Host: spec.HostPath(host)}})
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	defer got.release()
	if len(r.calls) != 0 {
		t.Fatalf("seed calls = %v, want none over a populated source", r.calls)
	}
}

// The engine fills a new named volume itself; a reader never starts a volume; a render-only
// regeneration starts nothing; a context with no box fills nothing.
func TestResolveDeployMounts_NoFillWhereTheEngineOrTheModeOwnsIt(t *testing.T) {
	f := newMountResolveFixture(t)
	r := recordSeeds(t)
	ro := false
	rc := seedCtx(f, map[string]spec.Mount{
		"named":  {Path: "/n", Type: "volume"},
		"reader": {Path: "/r", Type: "bind", Writable: &ro},
	})
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got.release()
	renderOnly := seedCtx(f, map[string]spec.Mount{"data": {Path: "/d", Type: "bind"}})
	renderOnly.RenderOnly = true
	got, err = resolveDeployMounts(context.Background(), renderOnly)
	if err != nil {
		t.Fatalf("render-only resolve: %v", err)
	}
	got.release()
	noBox := f.ctx(map[string]spec.Mount{"data": {Path: "/d", Type: "bind"}}, nil, false)
	got, err = resolveDeployMounts(context.Background(), noBox)
	if err != nil {
		t.Fatalf("no-box resolve: %v", err)
	}
	got.release()
	if len(r.calls) != 0 {
		t.Fatalf("seed calls = %v, want none for a named volume, a reader, a render-only run and a context with no box", r.calls)
	}
}

// An encrypted mount's plaintext is not mounted at resolve, so its fill waits for the caller to
// run the encrypted-volume plan first; then an empty plaintext starts as the box's content and a
// populated one is left alone.
func TestResolveDeployMounts_EncryptedFillWaitsForTheMount(t *testing.T) {
	f := newMountResolveFixture(t)
	r := recordSeeds(t)
	rc := seedCtx(f, map[string]spec.Mount{"s": {Path: "/s", Type: "encrypted"}})
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	defer got.release()
	if len(r.calls) != 0 {
		t.Fatalf("seed calls at resolve = %v, want none before the plaintext is mounted", r.calls)
	}
	if err := os.MkdirAll(got.encryptedSeeds[0].Source, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := got.seedEncrypted(rc.Seed); err != nil {
			t.Fatalf("seedEncrypted %d: %v", i, err)
		}
	}
	if len(r.calls) != 1 || r.calls[0][0] != "/s" {
		t.Fatalf("seed calls = %v, want one copy of /s into the plaintext (the second pass finds it filled)", r.calls)
	}
	if err := (*deployMounts)(nil).seedEncrypted(rc.Seed); err != nil {
		t.Fatalf("a nil resolve seeds nothing: %v", err)
	}
}
