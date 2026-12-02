package deploypod

import (
	"regexp"
	"strings"
	"testing"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// versionedDriverLib matches a host driver library pinned to one driver version
// (libcuda.so.620.73.04): the shape that broke every GPU unit on a driver upgrade.
var versionedDriverLib = regexp.MustCompile(`\.so\.[0-9]{3}\.[0-9]+`)

// assertStockCDIArgv asserts that an emitter uses the engine's STOCK CDI spec: no derived spec
// directory, no read-only driver-library bind, no loader-path override and no versioned driver
// path. Those four were the podman-6.2.0 workaround (opencharly/plugin-deploy-pod#127); the stock
// spec under keep-id is measured green on podman 6.2.1, docker and nerdctl.
func assertStockCDIArgv(t *testing.T, who string, argv []string) {
	t.Helper()
	if hasFlagName(argv, "--cdi-spec-dir") {
		t.Errorf("%s: carries --cdi-spec-dir, want the engine's stock CDI spec: %q", who, argv)
	}
	if hasReadOnlyBind(argv) {
		t.Errorf("%s: carries a read-only driver-library bind: %q", who, argv)
	}
	joined := strings.Join(argv, " ")
	if strings.Contains(joined, "LD_LIBRARY_PATH=") {
		t.Errorf("%s: overrides LD_LIBRARY_PATH: %q", who, argv)
	}
	if versionedDriverLib.MatchString(joined) {
		t.Errorf("%s: names a versioned driver library (breaks on a driver upgrade): %q", who, argv)
	}
}

// TestGPUEmittersUseTheStockCDISpec is the arm that fails if any emitter — the quadlet unit or one
// of the three argv builders — still carries the devices-only-spec workaround. The quadlet is
// asserted on GenerateQuadlet's real output, so the unit a host writes is what is checked.
func TestGPUEmittersUseTheStockCDISpec(t *testing.T) {
	binds := []deploykit.ResolvedBindMount{{Name: "data", HostPath: "/srv/data", ContPath: "/data"}}
	sel := selectionForTest(t, deploykit.Selection{}, "podman")

	qcfg := deploykit.QuadletConfig{
		BoxName: "box", Instance: "inst", ImageRef: "img", UID: 1000, GID: 1000,
		BindMounts: binds, GPU: true,
	}
	unit := deploykit.GenerateQuadlet(qcfg)
	if !strings.Contains(unit, "AddDevice=nvidia.com/gpu=all") {
		t.Errorf("quadlet: want AddDevice=nvidia.com/gpu=all:\n%s", unit)
	}
	if !strings.Contains(unit, "UserNS=keep-id:uid=1000,gid=1000") {
		t.Errorf("quadlet: want UserNS=keep-id:uid=1000,gid=1000:\n%s", unit)
	}
	for _, bad := range []string{"--cdi-spec-dir", "LD_LIBRARY_PATH=", ":ro\n"} {
		if strings.Contains(unit, bad) {
			t.Errorf("quadlet: carries %q, want the stock CDI spec:\n%s", bad, unit)
		}
	}
	if versionedDriverLib.MatchString(unit) {
		t.Errorf("quadlet: names a versioned driver library:\n%s", unit)
	}

	directArgv, err := directRunArgs(qcfg, binds, sel)
	if err != nil {
		t.Fatalf("directRunArgs: %v", err)
	}
	startArgv, err := buildStartArgs(sel, "img", 1000, 1000, nil, "ctr", nil, binds,
		true, "", nil, spec.SecurityConfig{}, nil, "/")
	if err != nil {
		t.Fatalf("buildStartArgs: %v", err)
	}
	shellArgv := buildShellArgs(sel.Target, "img", 1000, 1000, nil, nil, binds, true,
		"", "", nil, spec.SecurityConfig{}, "/", true)
	for name, argv := range map[string][]string{
		"directRunArgs":  directArgv,
		"buildStartArgs": startArgv,
		"buildShellArgs": shellArgv,
	} {
		if !hasFlagValue(argv, "--device", "nvidia.com/gpu=all") {
			t.Errorf("%s: want --device nvidia.com/gpu=all: %q", name, argv)
		}
		assertStockCDIArgv(t, name, argv)
	}
}
