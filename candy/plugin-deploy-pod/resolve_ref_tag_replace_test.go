package deploypod

import (
	"context"
	"testing"
)

// TestResolveDeployImageRef_ReplacesARecordedTag is the R7 regression for
// opencharly/plugin-deploy-pod#114 — the plugin's OWN sdk pin.
//
// A deploy entry may record a fully-qualified image ref that already carries a tag
// (`image: ghcr.io/opencharly/whisper:2026.325.2318`, Pattern B). `charly update <deploy> --tag
// <calver>` asks this resolver to move that ref to the new tag. Before the sdk adopted spec's
// tag-replace strip, `kit.ResolveShellImageRef` APPENDED unconditionally, so the config leg handed
// the engine `ghcr.io/opencharly/whisper:2026.325.2318:2026.332.0936` and it refused the ref as
// invalid — the deployment stayed on the old artifact while the build succeeded
// (opencharly/charly#1323).
//
// This FAILS on the pre-fix sdk pin (sdk v0.2026328.2124 -> spec v0.2026328.1115) and passes once
// the plugin's own require edge carries the fix: it is the coverage that fails without the change.
func TestResolveDeployImageRef_ReplacesARecordedTag(t *testing.T) {
	// A full ref takes the resolver's LooksLikeFullRef branch, so a nil executor is never touched
	// there (the branch returns before projectBoxRegistry).
	got := resolveDeployImageRef(context.Background(), nil,
		"tagproof",
		"ghcr.io/opencharly/whisper:2026.325.2318",
		"2026.332.0936",
	)
	const want = "ghcr.io/opencharly/whisper:2026.332.0936"
	if got != want {
		t.Fatalf("resolveDeployImageRef = %q, want %q — the requested tag must REPLACE the recorded one, not append a second", got, want)
	}
}
