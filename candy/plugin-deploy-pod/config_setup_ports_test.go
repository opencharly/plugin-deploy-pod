package deploypod

import (
	"context"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// TestResolveDeployPublications_NilOverlaySiblingsDeriveDistinctPorts is the task-#19 regression
// test: it FAILS on the pre-fix shape (the `if dc != nil && dc.Deploy != nil` guard in
// config_setup.go, before it was replaced by this test's target, resolveDeployPublications) and PASSES
// once a nil dc/dc.Deploy self-heals into an empty overlay instead of skipping resolution.
//
// Reproduces the exact real-world collision (see /tmp/terminus-rca.md, task #19): a disposable
// check bed's first-ever `charly config` runs in a fresh XDG-isolated environment with NO
// per-host overlay yet — dc is nil going in, exactly like loadDeploy's documented contract for an
// absent overlay. The pre-fix guard skipped port resolution entirely in that state, leaving
// meta.Port as the image label's bare container port ("18794"), which quadlet rendering then
// treats as a literal host==container 1:1 publish — so every deploy sharing that container port
// (all nine check-pod-derived beds) collided on the identical literal host port 18794.
//
// This test drives resolveDeployPublications twice against the SAME dc (starting nil, exactly like two
// sibling beds' first configs against the same real ~/.config/charly/charly.yml) with two
// DIFFERENT deploy keys sharing container port 18794 — mirroring check-tunnel-pod and
// check-stepkind-emit-pod. It asserts: (1) a nil dc/dc.Deploy no longer skips resolution — each
// call must persist a genuine resolved H:C pin, never the bare unresolved container port; and
// (2) HeldPublications correctly differentiates the two sibling keys once resolved into the
// same overlay, so they land on DISTINCT host ports — never colliding.
func TestResolveDeployPublications_NilOverlaySiblingsDeriveDistinctPorts(t *testing.T) {
	saveStub := &saveDeployStub{}
	saveStub.install(t)
	ex := sdk.NewInProcExecutor(&fakeVolumeExecutorServiceClient{})
	meta := &spec.BoxMetadata{Endpoint: map[string]spec.Endpoint{"web": {Port: 18794, Transport: "tcp"}}}

	var dc *deploykit.DeployConfig // nil: no per-host overlay yet — a fresh bed's first config

	key1 := spec.DeployKey("check-tunnel-pod", "")
	r1, err := resolveDeployPublications(context.Background(), ex, &dc, key1, meta, map[string]spec.Publication{"web": {}})
	if err != nil {
		t.Fatalf("resolveDeployPublications() [first call, nil overlay] error = %v", err)
	}
	if dc == nil || dc.Deploy == nil {
		t.Fatal("resolveDeployPublications() left dc/dc.Deploy nil after a nil-overlay first config — the task #19 bug: publication silently skipped")
	}
	if rec := dc.Deploy[key1].Publication["web"]; rec.Port == 0 || rec != r1["web"] || rec.Mode != "derived" {
		t.Fatalf("dc.Deploy[%q].Publication = %+v, want the recorded derived publication %+v", key1, dc.Deploy[key1].Publication, r1)
	}

	key2 := spec.DeployKey("check-stepkind-emit-pod", "")
	r2, err := resolveDeployPublications(context.Background(), ex, &dc, key2, meta, map[string]spec.Publication{"web": {}})
	if err != nil {
		t.Fatalf("resolveDeployPublications() [second call, sibling key, same dc] error = %v", err)
	}
	if r2["web"].Port == r1["web"].Port {
		t.Fatalf("both sibling deploys (sharing guest port 18794) published on the SAME host port %d — the exact collision task #19 fixes", r1["web"].Port)
	}
	if !saveStub.called {
		t.Error("resolveDeployPublications() did not persist via the locked mutation")
	}
}

// TestResolveDeployPublications_NilDcPointerSelfHeals covers the more degenerate nil case: dc is a nil
// *deploykit.DeployConfig (not merely a non-nil DeployConfig with a nil Deploy) — the shape
// loadDeploy returns when the plugin-side load itself fails (a load error, not merely "absent").
// Mirrors persistResourceCaps' own *dc == nil branch (config_setup_helpers.go), which
// resolveDeployPublications shares.
func TestResolveDeployPublications_NilDcPointerSelfHeals(t *testing.T) {
	saveStub := &saveDeployStub{}
	saveStub.install(t)
	ex := sdk.NewInProcExecutor(&fakeVolumeExecutorServiceClient{})
	meta := &spec.BoxMetadata{Endpoint: map[string]spec.Endpoint{"web": {Port: 18794, Transport: "tcp"}}}

	var dc *deploykit.DeployConfig
	key := spec.DeployKey("check-preempt-arbiter-pod", "")
	if _, err := resolveDeployPublications(context.Background(), ex, &dc, key, meta, map[string]spec.Publication{"web": {}}); err != nil {
		t.Fatalf("resolveDeployPublications() error = %v", err)
	}
	if dc == nil || dc.Deploy == nil {
		t.Fatal("resolveDeployPublications() left dc nil — a nil dc pointer must self-heal into an empty DeployConfig, exactly like persistResourceCaps")
	}
	if _, ok := dc.Deploy[key]; !ok {
		t.Fatalf("dc.Deploy[%q] missing after resolution", key)
	}
}

// TestResolveDeployPublications_NoEndpointsIsNoop asserts the fix does not regress the zero-port case: a box
// with no container ports and no pin must resolve to nothing and never call saveDeploy.
func TestResolveDeployPublications_NoEndpointsIsNoop(t *testing.T) {
	saveStub := &saveDeployStub{}
	saveStub.install(t)
	ex := sdk.NewInProcExecutor(&fakeVolumeExecutorServiceClient{})
	meta := &spec.BoxMetadata{}

	var dc *deploykit.DeployConfig
	key := spec.DeployKey("check-addcandy-pod", "")
	if _, err := resolveDeployPublications(context.Background(), ex, &dc, key, meta, nil); err != nil {
		t.Fatalf("resolveDeployPublications() error = %v", err)
	}
	if saveStub.called {
		t.Error("resolveDeployPublications() wrote for a box with no endpoints — want a no-op")
	}
}

// TestResolveDeployPublications_EmptyPublishPublishesNothing proves D-DEF-6/D-PUB-1 at the plugin
// seam: a deployment whose resolved publish map is empty publishes nothing. "Publish every
// provided endpoint" is the entry default `publish: {default: {}}`, which charly's linker expands
// over the declared endpoints before this plugin sees the entry; an empty map is not that form.
func TestResolveDeployPublications_EmptyPublishPublishesNothing(t *testing.T) {
	saveStub := &saveDeployStub{}
	saveStub.install(t)
	ex := sdk.NewInProcExecutor(&fakeVolumeExecutorServiceClient{})
	meta := &spec.BoxMetadata{Endpoint: map[string]spec.Endpoint{"web": {Port: 8080, Transport: "tcp"}}}

	var dc *deploykit.DeployConfig
	key := spec.DeployKey("check-empty-publish-pod", "")
	got, err := resolveDeployPublications(context.Background(), ex, &dc, key, meta, nil)
	if err != nil {
		t.Fatalf("resolveDeployPublications() error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("realized = %+v, want no publication for an empty resolved publish map", got)
	}
	if saveStub.called {
		t.Error("resolveDeployPublications() wrote for an empty resolved publish map — want a no-op")
	}
}

// TestEnsureDeployEntryImage_FirstConfigStaysWritable is the plugin-deploy-pod#93 regression arm.
// A deploy absent from the per-host config gets its `image:` in its own locked mutation BEFORE the
// other per-deploy writers, so every later write in the same `charly config` run — and every retry
// — passes deploykit's degraded-load guard instead of refusing on an entry the loader cannot read.
// Before the fix, the port resolution created the entry with its port record alone and the
// project-volume write then failed with "N deploy entr(y|ies) but only M load", which made the
// deploy permanently unconfigurable.
func TestEnsureDeployEntryImage_FirstConfigStaysWritable(t *testing.T) {
	saveStub := &saveDeployStub{}
	saveStub.install(t)
	fake := &fakeVolumeExecutorServiceClient{}
	ex := sdk.NewInProcExecutor(fake)
	key := spec.DeployKey("nrgenproof", "")
	const image = "ghcr.io/opencharly/immich-cdi:2026.328.1448"

	var dc *deploykit.DeployConfig // no per-host overlay yet: a first-time config

	if err := ensureDeployEntryImage(context.Background(), ex, &dc, key, image); err != nil {
		t.Fatalf("ensureDeployEntryImage() error = %v", err)
	}
	entry, ok := dc.Deploy[key]
	if !ok || entry.Image != image {
		t.Fatalf("entry after ensure = %+v (present=%v), want image %q — an entry without `image:` cannot load, and the next writer is then refused", entry, ok, image)
	}

	// The writers that follow in the same run must preserve it.
	if _, err := resolveDeployPublications(context.Background(), ex, &dc, key, &spec.BoxMetadata{Endpoint: map[string]spec.Endpoint{"web": {Port: 2283, Transport: "tcp"}}}, map[string]spec.Publication{"web": {}}); err != nil {
		t.Fatalf("resolveDeployPublications() after ensure error = %v", err)
	}
	entry = dc.Deploy[key]
	if entry.Image != image {
		t.Errorf("image = %q after port resolution, want %q preserved", entry.Image, image)
	}
	if len(entry.Publication) != 1 {
		t.Errorf("Publication = %v, want one recorded publication", entry.Publication)
	}
}

// TestEnsureDeployEntryImage_HealsPartialAndLeavesComplete proves the other two dispositions: an
// entry an older run left with a `publication` record only is healed, and a complete entry is left
// untouched (the mutation reports no change, so nothing is written).
func TestEnsureDeployEntryImage_HealsPartialAndLeavesComplete(t *testing.T) {
	ex := sdk.NewInProcExecutor(&fakeVolumeExecutorServiceClient{})
	key := spec.DeployKey("legacy", "")
	const image = "ghcr.io/opencharly/immich-cdi:2026.328.1448"

	t.Run("partial entry is healed", func(t *testing.T) {
		dc := &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{key: {Publication: map[string]spec.PublicationRecord{"web": {Address: "127.0.0.1", Port: 42283, Mode: "derived"}}}}}
		saveStub := &saveDeployStub{disk: dc}
		saveStub.install(t)
		if err := ensureDeployEntryImage(context.Background(), ex, &dc, key, image); err != nil {
			t.Fatalf("ensureDeployEntryImage() error = %v", err)
		}
		if got := dc.Deploy[key].Image; got != image {
			t.Errorf("image = %q, want %q (the partial entry must be healed)", got, image)
		}
	})

	t.Run("complete entry is untouched", func(t *testing.T) {
		dc := &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{key: {Image: image}}}
		saveStub := &saveDeployStub{disk: dc}
		saveStub.install(t)
		if err := ensureDeployEntryImage(context.Background(), ex, &dc, key, image); err != nil {
			t.Fatalf("ensureDeployEntryImage() error = %v", err)
		}
		if saveStub.called {
			t.Error("ensureDeployEntryImage() wrote an entry that already carried its image — want a no-op")
		}
	})
}
