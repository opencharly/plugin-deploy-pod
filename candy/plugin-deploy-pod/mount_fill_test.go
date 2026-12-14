package deploypod

import (
	"slices"
	"strings"
	"testing"

	"github.com/opencharly/spec/spec"
)

// A direct launch runs the deployment's fill; a unit runs its own, and a deployment without a plan
// has nothing to run.
func TestStartFillArgv(t *testing.T) {
	t.Setenv("CHARLY_STATE_HOME", t.TempDir())
	argv := func(mode, instance string) []string {
		t.Helper()
		got, err := startFillArgv(mode, "web", instance)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := argv("direct", ""); got != nil {
		t.Fatalf("no plan: %v, want nothing", got)
	}
	mounts := []spec.MountFill{{Volume: "web--cmd", Path: "/var/lib/cmd", Pull: []spec.Pull{map[string]any{"command": "true", "guard": map[string]any{"creates": "/var/lib/cmd/done"}}}}}
	for _, instance := range []string{"", "b"} {
		if _, _, err := writeMountFill("web", instance, mounts); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := argv("direct", ""), []string{"config", "fill", "web"}; !slices.Equal(got, want) {
		t.Fatalf("direct: %v, want %v", got, want)
	}
	if got, want := argv("direct", "b"), []string{"config", "fill", "web", "-i", "b"}; !slices.Equal(got, want) {
		t.Fatalf("instance: %v, want %v", got, want)
	}
	if got := argv("quadlet", ""); got != nil {
		t.Fatalf("quadlet: %v, want nothing", got)
	}
}

// A configuration is refused where no unit or launch would run its command rows.
func TestRefuseUnrunFill(t *testing.T) {
	fill := []spec.MountFill{{Volume: "web--cmd"}}
	if err := refuseUnrunFill("systemd-unit", fill); err == nil || !strings.Contains(err.Error(), "run_mode=systemd-unit") {
		t.Fatalf("systemd-unit with a fill: %v, want a refusal naming the mode", err)
	}
	for _, mode := range []string{"quadlet", "direct"} {
		if err := refuseUnrunFill(mode, fill); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	if err := refuseUnrunFill("systemd-unit", nil); err != nil {
		t.Fatalf("systemd-unit without a fill: %v", err)
	}
}
