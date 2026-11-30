package deploypod

import (
	"strings"
	"testing"
)

// TestNestedOverlayProjectNotMountedError proves the changed error branch names the contract's
// real fix (layer path + local placement) and no longer the retired local `path:` guidance that
// the volume-sharing schema rejects.
func TestNestedOverlayProjectNotMountedError(t *testing.T) {
	err := nestedOverlayProjectNotMountedError("/home/u/repo")
	if err == nil {
		t.Fatal("expected an error")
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
	if strings.Contains(msg, "host: %s, path:") || strings.Contains(msg, "host: /home/u/repo, path:") {
		t.Errorf("message still offers a local path: %s", msg)
	}
}
