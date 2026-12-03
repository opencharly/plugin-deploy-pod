package deploypod

import (
	"testing"

	"github.com/opencharly/spec/spec"
)

// TestGenerateResolveRequestScopesAddCandyRefs: prepare-venue's build:generate request carries the
// overlay's add_candy refs SCOPED to the base box it composes, deduped. An unscoped ref collapses
// every deploy into one arbiter scope (#739); a missing ref leaves a remote add_candy out of the
// envelope (opencharly/plugin-fleet#70).
func TestGenerateResolveRequestScopesAddCandyRefs(t *testing.T) {
	plans := []*spec.InstallPlan{
		{Box: "app", Candy: "app", AddCandies: []string{"svc-secret", "@github.com/opencharly/layer-qdrant:v2026.320.0515"}},
		{Box: "app", Candy: "svc-secret", AddCandies: []string{"svc-secret"}},
	}
	req := generateResolveRequest(plans, "app", "/proj")
	if len(req.Boxes) != 1 || req.Boxes[0] != "app" || req.Dir != "/proj" {
		t.Fatalf("request = %+v, want Boxes [app] and Dir /proj", req)
	}
	want := []spec.ExtraCandyRef{
		{Ref: "svc-secret", Scope: spec.BoxScope("app")},
		{Ref: "@github.com/opencharly/layer-qdrant:v2026.320.0515", Scope: spec.BoxScope("app")},
	}
	if len(req.ExtraCandyRefs) != len(want) {
		t.Fatalf("ExtraCandyRefs = %+v, want %+v (each add_candy once, scoped to the base box)", req.ExtraCandyRefs, want)
	}
	for i, r := range req.ExtraCandyRefs {
		if r != want[i] {
			t.Errorf("ExtraCandyRefs[%d] = %+v, want %+v", i, r, want[i])
		}
	}
}
