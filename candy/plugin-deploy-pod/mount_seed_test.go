package deploypod

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// seedRecorder replaces the sdk's volume fill and records each request.
type seedRecorder struct {
	fills []deploykit.VolumeFill
}

func recordSeeds(t *testing.T) *seedRecorder {
	t.Helper()
	r := &seedRecorder{}
	orig := fillVolume
	t.Cleanup(func() { fillVolume = orig })
	fillVolume = func(f deploykit.VolumeFill) error {
		r.fills = append(r.fills, f)
		return nil
	}
	return r
}

func seedCtx(f mountResolveFixture, mounts map[string]spec.Mount) mountResolveContext {
	rc := f.ctx(mounts, nil, false)
	rc.Seed = &boxSeed{Engine: "podman", ImageRef: "example.invalid/box:1", Meta: &spec.BoxMetadata{UID: 1000, GID: 1000}}
	return rc
}

// D-VOL-7: a bind volume with no `from:` is filled from the box's content at the mount's guest
// path, into its own storage, under its realized name.
func TestResolveDeployMounts_BindSourceStartsAsBoxContent(t *testing.T) {
	f := newMountResolveFixture(t)
	r := recordSeeds(t)
	got, err := resolveDeployMounts(context.Background(), seedCtx(f, map[string]spec.Mount{"data": {Path: "/etc/skel", Type: "bind"}}))
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got.release()
	src := filepath.Join(f.dataHome, "volume", "app--data")
	if len(r.fills) != 1 {
		t.Fatalf("fills = %v, want one", r.fills)
	}
	fill := r.fills[0]
	if fill.BoxPath != "/etc/skel" || fill.Dest != src || fill.Volume != "app--data" || fill.LockRoot == "" || fill.ImageRef != "example.invalid/box:1" {
		t.Fatalf("fill = %+v, want /etc/skel of the box into %s", fill, src)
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
	renderOnly := seedCtx(f, map[string]spec.Mount{"data": {Path: "/d", Type: "bind"}})
	renderOnly.RenderOnly = true
	noBox := f.ctx(map[string]spec.Mount{"data": {Path: "/d", Type: "bind"}}, nil, false)
	for _, c := range []mountResolveContext{rc, renderOnly, noBox} {
		got, err := resolveDeployMounts(context.Background(), c)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		got.release()
	}
	if len(r.fills) != 0 {
		t.Fatalf("fills = %v, want none for a named volume, a reader, a render-only run and a context with no box", r.fills)
	}
}

// D-VOL-7: a node's `from:` names another volume node, whose storage is cloned, for a reader and
// for an engine-backed destination too.
func TestResolveDeployMounts_FromAnotherVolumeIsCloned(t *testing.T) {
	f := newMountResolveFixture(t)
	r := recordSeeds(t)
	ro := false
	rc := seedCtx(f, map[string]spec.Mount{
		"a": {Path: "/a", Name: "copy"},
		"b": {Path: "/b", Name: "engine-copy", Writable: &ro},
	})
	rc.Volumes = map[string]spec.VolumeFields{
		"models":      {},
		"copy":        {From: "models"},
		"engine-copy": {From: "models", Type: "volume"},
	}
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got.release()
	source := filepath.Join(f.dataHome, "volume", "models")
	if len(r.fills) != 2 {
		t.Fatalf("fills = %+v, want two clones", r.fills)
	}
	for _, fill := range r.fills {
		if fill.SourceVolume != source || fill.BoxPath != "" {
			t.Errorf("fill = %+v, want a clone of %s", fill, source)
		}
	}
	if r.fills[1].Dest != "charly-engine-copy" {
		t.Errorf("engine destination = %q", r.fills[1].Dest)
	}
}

// `from:` naming no volume node is a box, whose content at the guest path is copied; a name that
// is neither is refused.
func TestResolveDeployMounts_FromABoxOrRefused(t *testing.T) {
	f := newMountResolveFixture(t)
	r := recordSeeds(t)
	rc := seedCtx(f, map[string]spec.Mount{"a": {Path: "/a", Name: "v"}})
	rc.Volumes = map[string]spec.VolumeFields{"v": {From: "seedbox"}}
	rc.BoxImage = func(box string) (string, *spec.BoxMetadata, error) {
		return "example.invalid/" + box + ":2", &spec.BoxMetadata{UID: 1000, GID: 1000}, nil
	}
	got, err := resolveDeployMounts(context.Background(), rc)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got.release()
	if len(r.fills) != 1 || r.fills[0].ImageRef != "example.invalid/seedbox:2" || r.fills[0].BoxPath != "/a" {
		t.Fatalf("fills = %+v, want /a of seedbox", r.fills)
	}
	rc.BoxImage = func(string) (string, *spec.BoxMetadata, error) { return "", nil, errors.New("no local image") }
	if _, err := resolveDeployMounts(context.Background(), rc); err == nil || !strings.Contains(err.Error(), `from: "seedbox"`) {
		t.Fatalf("err = %v, want a refusal naming the from", err)
	}
}

// An encrypted mount's plaintext is not mounted at resolve, so its fill waits for the caller to
// run the encrypted-volume plan first.
func TestResolveDeployMounts_EncryptedFillWaitsForTheMount(t *testing.T) {
	f := newMountResolveFixture(t)
	r := recordSeeds(t)
	got, err := resolveDeployMounts(context.Background(), seedCtx(f, map[string]spec.Mount{"s": {Path: "/s", Type: "encrypted"}}))
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	defer got.release()
	if len(r.fills) != 0 {
		t.Fatalf("fills at resolve = %v, want none before the plaintext is mounted", r.fills)
	}
	if err := got.fillEncrypted(context.Background()); err != nil {
		t.Fatalf("fillEncrypted: %v", err)
	}
	if len(r.fills) != 1 || r.fills[0].BoxPath != "/s" {
		t.Fatalf("fills = %v, want one of /s into the plaintext", r.fills)
	}
	if err := (*deployMounts)(nil).fillEncrypted(context.Background()); err != nil {
		t.Fatalf("a nil resolve seeds nothing: %v", err)
	}
}
