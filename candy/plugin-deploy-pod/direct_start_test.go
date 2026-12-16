package deploypod

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/opencharly/sdk/deploykit"
)

type probeVenue struct {
	script string
	out    string
	err    error
}

func (v *probeVenue) VenueCapture(_ context.Context, script string) (string, error) {
	v.script = script
	return v.out, v.err
}

func (v *probeVenue) VenueRunSilent(context.Context, string) error { return nil }

// TestDirectContainerExists pins the probe a direct-mode start makes for a container charly stop
// left behind: present/absent answers only, the engine's inspect under the selection's own
// binary, and an unreachable venue or an unreadable answer is an error rather than absence.
func TestDirectContainerExists(t *testing.T) {
	sel := selectionForTest(t, deploykit.Selection{}, "podman")

	v := &probeVenue{out: "present\n"}
	ok, err := directContainerExists(context.Background(), v, sel, "charly-demo")
	if err != nil || !ok {
		t.Fatalf("present answer: got %v, %v; want true, nil", ok, err)
	}
	if !strings.Contains(v.script, "'inspect'") || !strings.Contains(v.script, "'charly-demo'") {
		t.Errorf("probe script = %q, want the engine inspect of the named container", v.script)
	}

	if ok, err := directContainerExists(context.Background(), &probeVenue{out: "absent\n"}, sel, "charly-demo"); err != nil || ok {
		t.Fatalf("absent answer: got %v, %v; want false, nil", ok, err)
	}
	if _, err := directContainerExists(context.Background(), &probeVenue{err: errors.New("venue unreachable")}, sel, "charly-demo"); err == nil {
		t.Error("a venue error must be reported, not read as absence")
	}
	if _, err := directContainerExists(context.Background(), &probeVenue{out: "maybe\n"}, sel, "charly-demo"); err == nil {
		t.Error("an unrecognised probe answer must be reported, not read as absence")
	}
}

// TestDirectStartRunArgv pins the direct-mode start argv: no existing container runs the resolved
// launch argv; an existing container (stopped by charly stop) is started with `<engine> start
// <name>` instead of launching a second container under the same name; both keep the exclusive
// volume lease wrapper and the resolved engine connection flags.
func TestDirectStartRunArgv(t *testing.T) {
	sel := selectionForTest(t, deploykit.Selection{}, "podman")
	run := []string{"podman", "run", "--name", "charly-demo", "img"}

	if got := directStartRunArgv(run, sel, "app", "", "charly-demo", nil, false); !slices.Equal(got, run) {
		t.Errorf("no existing container: got %v, want %v", got, run)
	}
	if got := directStartRunArgv(run, sel, "app", "", "charly-demo", nil, true); !slices.Equal(got, []string{"podman", "start", "charly-demo"}) {
		t.Errorf("existing container: got %v, want podman start charly-demo", got)
	}

	locks := []string{"/state/volume/app--db.lease"}
	got := directStartRunArgv(run, sel, "app", "", "charly-demo", locks, true)
	if len(got) == 0 || got[0] != "flock" || !slices.Contains(got, "start") || !slices.Contains(got, "charly-demo") {
		t.Errorf("leased existing-container start = %v, want a lease-wrapped engine start", got)
	}

	csel := selectionForTest(t, deploykit.Selection{}, "containerd")
	cgot := directStartRunArgv(run, csel, "app", "", "charly-demo", nil, true)
	if !slices.Contains(cgot, "--address") || !slices.Contains(cgot, "--namespace") || !slices.Contains(cgot, "start") {
		t.Errorf("containerd existing-container start = %v, want the resolved address/namespace and start", cgot)
	}
}
