package deploypod

import (
	"errors"
	"testing"

	"github.com/opencharly/sdk/kit"
)

// A cache that cannot be cleared after an overlay build is the deploy's error, never a silent success
// that leaves the next status run reading a stale image list.
func TestOverlayImageBuiltReturnsTheInvalidationError(t *testing.T) {
	saved := kit.InvalidateImageCache
	t.Cleanup(func() { kit.InvalidateImageCache = saved })

	cleared := 0
	kit.InvalidateImageCache = func() error { cleared++; return nil }
	if ref, err := overlayImageBuilt("img:1"); err != nil || ref != "img:1" || cleared != 1 {
		t.Fatalf("built = %q, %v, cleared %d; want img:1, nil, 1", ref, err, cleared)
	}

	boom := errors.New("boom")
	kit.InvalidateImageCache = func() error { return boom }
	if _, err := overlayImageBuilt("img:2"); !errors.Is(err, boom) {
		t.Fatalf("err = %v; want the invalidation error", err)
	}
}
