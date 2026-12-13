package deploypod

import (
	"context"
	"fmt"
	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/spec"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain gives this package the same per-run XDG_CONFIG_HOME override charly's own TestMain
// (charly/test_main_test.go) established after the 2026-07-20 host-state-leak RCA — the R3
// generalization applied to the package that INHERITED the per-host-overlay write when the
// "pod-config-*" seams collapsed plugin-side (#55 Cone A Unit 2 / coneC-dsh).
//
// Why the package needs it even though every current test stubs its writes: the write path
// (saveDeploy / mutateDeploy → deploykit.SaveDeployConfig) resolves the overlay path
// INDEPENDENTLY through kit.DefaultDeployConfigPath (kit.DeployConfigEnv if set, else
// os.UserConfigDir() + "charly/charly.yml"). Nothing about that path consults a package var, so
// per-test var stubs protect only the tests that remember to install them: a new test that drives
// runConfig, resolveDeployPublications or persistResourceCaps without a stub writes the OPERATOR'S REAL
// ~/.config/charly/charly.yml. This host carried exactly that residue — a `check-addcandy-pod`
// entry whose resolved_image was the literal test constant `check-addcandy-pod-overlay:abc123`
// (removed via `charly deploy reset`). The stubs are the per-test contract; this is the floor
// underneath them, so "forgot to isolate" degrades to a temp dir instead of the operator's config.
//
// XDG_CONFIG_HOME, not kit.DeployConfigEnv, and for the reason charly's TestMain documents at
// length: kit.DeployConfigEnv wins unconditionally when non-empty, so setting it package-wide
// would shadow (and collapse into one shared file) every test that isolates via its own
// XDG_CONFIG_HOME. XDG_CONFIG_HOME composes with both mechanisms.
//
// Every CHARLY_ variable of the host is cleared for the same reason: an exported one wins over that
// temp dir and over every test's own, and the suite would write the document or the root it names.
//
// The host's engines and service manager are kept out the same way: a stub of each, which only
// fails, stands ahead of them on PATH, so no test stops, removes or starts anything on the host. A
// test that needs an engine puts its own fake ahead of the stubs.
func TestMain(m *testing.M) {
	configHomeDir, err := os.MkdirTemp("", "charly-deploypod-test-xdg-config-home-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: create per-run XDG_CONFIG_HOME temp dir: %v\n", err)
		os.Exit(1)
	}
	if err := os.Setenv("XDG_CONFIG_HOME", configHomeDir); err != nil {
		_ = os.RemoveAll(configHomeDir)
		fmt.Fprintf(os.Stderr, "TestMain: set XDG_CONFIG_HOME: %v\n", err)
		os.Exit(1)
	}

	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(name, "CHARLY_") {
			continue
		}
		if err := os.Unsetenv(name); err != nil {
			_ = os.RemoveAll(configHomeDir)
			fmt.Fprintf(os.Stderr, "TestMain: unset %s: %v\n", name, err)
			os.Exit(1)
		}
	}

	if err := stubHostTools(filepath.Join(configHomeDir, "bin")); err != nil {
		_ = os.RemoveAll(configHomeDir)
		fmt.Fprintf(os.Stderr, "TestMain: stub the host tools: %v\n", err)
		os.Exit(1)
	}

	// No test has a host to read a project from; a test that needs a project's publish: supplies a
	// tree (stubProjectTree).
	loadProjectPublish = func(context.Context, *sdk.Executor, string, string) (map[string]spec.Publication, error) {
		return nil, nil
	}

	// os.Exit runs no deferred calls, so the cleanup happens around the captured m.Run().
	code := m.Run()
	_ = os.RemoveAll(configHomeDir)
	os.Exit(code)
}

// stubHostTools writes a failing stand-in of each host tool that changes containers or units into
// dir and puts dir first on PATH.
func stubHostTools(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, tool := range []string{"podman", "docker", "nerdctl", "systemctl"} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			return err
		}
	}
	return os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// stubProjectTree makes the project node of each key in tree the one loadProjectNode reads, and
// restores the real publish reader for the rest of the test.
func stubProjectTree(t *testing.T, tree map[string]spec.DeployNode) {
	t.Helper()
	publish, merged, dir := loadProjectPublish, mergedProjectTree, projectDirOf
	t.Cleanup(func() { loadProjectPublish, mergedProjectTree, projectDirOf = publish, merged, dir })
	loadProjectPublish = readProjectPublish
	mergedProjectTree = func(context.Context, *sdk.Executor, string) (map[string]spec.DeployNode, error) { return tree, nil }
	projectDirOf = func(context.Context, *sdk.Executor, string) (string, error) { return "project", nil }
}
