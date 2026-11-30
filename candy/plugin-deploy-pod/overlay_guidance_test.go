package deploypod

import (
	"strings"
	"testing"

	"github.com/opencharly/spec/spec"
)

// TestResolveOverlayVenuePaths drives the PRODUCTION branch the overlay build calls, all three
// arms: no parent volumes (a flat deploy is a no-op), a parent volume covering the project tree
// (translated), and a parent volume list that does not cover it — the refusal, which names the
// contract's real fix (the layer's path + sharing, the local placement's type + host) and never
// the retired local `path:` guidance.
func TestResolveOverlayVenuePaths(t *testing.T) {
	project := "/home/u/repo"

	if got, cf, err := resolveOverlayVenuePaths(project, project+"/.build/x/Containerfile", nil); err != nil || got != project || cf != project+"/.build/x/Containerfile" {
		t.Errorf("flat deploy: (%q,%q,%v), want the paths unchanged", got, cf, err)
	}

	vols := []spec.ParentVolume{{Host: project, ContainerPath: "/workspace"}}
	venue, cf, err := resolveOverlayVenuePaths(project, project+"/.build/x/Containerfile", vols)
	if err != nil {
		t.Fatalf("covered project: %v", err)
	}
	if venue != "/workspace" || cf != "/workspace/.build/x/Containerfile" {
		t.Errorf("covered project: venue=%q cf=%q, want the venue paths", venue, cf)
	}

	_, _, err = resolveOverlayVenuePaths(project, project+"/cf", []spec.ParentVolume{{Host: "/elsewhere", ContainerPath: "/workspace"}})
	if err == nil {
		t.Fatal("an uncovered project tree must be refused")
	}
	msg := err.Error()
	for _, want := range []string{
		"declare a volume with `sharing: exclusive` and `path: /workspace` in the parent's layer",
		"`volume: [{name: project, type: bind, host: /home/u/repo}]`",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "host: /home/u/repo, path:") {
		t.Errorf("message still offers a local path: %s", msg)
	}
}
