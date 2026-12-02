package deploypod

import (
	"strings"
	"testing"
)

// TestCDIKeepIDPreflight pins the refusal to exactly the broken release and the shape it breaks:
// a keep-id podman unit with a CDI GPU device on podman 6.2.0. Every neighbour passes.
func TestCDIKeepIDPreflight(t *testing.T) {
	cases := []struct {
		name       string
		engine     string
		gpu        bool
		privileged bool
		version    string
		refuse     bool
	}{
		{"podman 6.2.0 + gpu", "podman", true, false, "podman version 6.2.0\n", true},
		{"podman 6.2.1 + gpu", "podman", true, false, "podman version 6.2.1\n", false},
		{"podman 6.1.4 + gpu", "podman", true, false, "podman version 6.1.4\n", false},
		{"podman 6.2.0 without gpu", "podman", false, false, "podman version 6.2.0\n", false},
		// A privileged unit carries no CDI device, so 6.2.0's idmapped CDI mounts never arise.
		{"podman 6.2.0 + gpu, privileged", "podman", true, true, "podman version 6.2.0\n", false},
		{"docker + gpu", "docker", true, false, "Docker version 29.10.1, build c48360f51c\n", false},
		{"unreadable version", "podman", true, false, "", false},
	}
	for _, c := range cases {
		err := cdiKeepIDPreflight(c.engine, c.gpu, c.privileged, c.version)
		if (err != nil) != c.refuse {
			t.Errorf("%s: refuse=%v, err=%v", c.name, c.refuse, err)
		}
		if err != nil && !strings.Contains(err.Error(), "upgrade podman") {
			t.Errorf("%s: the refusal must name the remedy, got %v", c.name, err)
		}
	}
}
