package deploypod

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
)

// hostEnvProbe marks the child run of TestSuiteIgnoresHostCharlyVariables. It carries no CHARLY_
// prefix, so TestMain leaves it set.
const hostEnvProbe = "DEPLOYPOD_HOST_ENV_PROBE"

// TestSuiteIgnoresHostCharlyVariables runs this test binary again with each variable that names a
// deploy document pointing at one, and saves through the real write path there: the document
// stays byte-identical, because TestMain clears the variable.
func TestSuiteIgnoresHostCharlyVariables(t *testing.T) {
	if os.Getenv(hostEnvProbe) != "" {
		empty := func() (*deploykit.DeployConfig, error) { return &deploykit.DeployConfig{}, nil }
		// The config holds no node, so the marshal callback is never called.
		noNodes := func(string, *deploykit.DeployNode) (*yaml.Node, error) { return nil, nil }
		if err := deploykit.SaveDeployConfig(&deploykit.DeployConfig{}, noNodes, empty, context.Background()); err != nil {
			t.Fatalf("SaveDeployConfig: %v", err)
		}
		return
	}
	const seed = "# the host's own document, which holds no deployment\n"
	for _, name := range []string{kit.DeployConfigEnv, "CHARLY_CONFIG_HOME"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			doc := filepath.Join(dir, "charly.yml")
			if err := os.WriteFile(doc, []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			value := dir
			if name == kit.DeployConfigEnv {
				value = doc
			}
			child := exec.Command(os.Args[0], "-test.run=^TestSuiteIgnoresHostCharlyVariables$")
			child.Env = append(os.Environ(), hostEnvProbe+"=1", name+"="+value)
			if out, err := child.CombinedOutput(); err != nil {
				t.Fatalf("child: %v\n%s", err, out)
			}
			if got, err := os.ReadFile(doc); err != nil || string(got) != seed {
				t.Errorf("the document %s names = %q, %v; want it untouched", name, got, err)
			}
		})
	}
}

// TestSuiteNeverReachesTheHostEngine runs this test binary again with a recording engine ahead on
// PATH, standing in for the host's, and removes a container there: the host's engine sees no call,
// because TestMain's stub stands in front of it.
func TestSuiteNeverReachesTheHostEngine(t *testing.T) {
	if os.Getenv(hostEnvProbe) != "" {
		// The stub only fails; the recording engine would succeed.
		if err := exec.Command("podman", "rm", "-f", "charly-web").Run(); err == nil {
			t.Fatal("podman rm succeeded: the call reached an engine")
		}
		return
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	host := "#!/bin/sh\necho \"$*\" >>'" + calls + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(host), 0o755); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestSuiteNeverReachesTheHostEngine$")
	child.Env = append(os.Environ(), hostEnvProbe+"=1", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := child.CombinedOutput()
	if got, readErr := os.ReadFile(calls); !errors.Is(readErr, fs.ErrNotExist) {
		t.Errorf("the host engine saw %q (%v)", got, readErr)
	}
	if err != nil {
		t.Errorf("child: %v\n%s", err, out)
	}
}
