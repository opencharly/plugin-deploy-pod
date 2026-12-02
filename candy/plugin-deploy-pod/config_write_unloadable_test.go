package deploypod

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/spec"
	"google.golang.org/grpc"
)

// unloadableOverlay makes the per-host overlay read fail the way an overlay whose entries the current
// schema rejects fails (opencharly/plugin-deploy-pod#137), and restores the real read afterwards.
func unloadableOverlay(t *testing.T) {
	t.Helper()
	orig := readHostOverlay
	readHostOverlay = func(context.Context, *sdk.Executor) (*deploykit.DeployConfig, error) {
		return nil, errors.New(`node "comfyui-cdi": pod: #PodValue: 9 errors in empty disjunction`)
	}
	t.Cleanup(func() { readHostOverlay = orig })
}

// A write over an overlay that exists but does not load must refuse and leave the file untouched.
// Before #137 the cycle's read degraded to an empty config, the mutation added its one entry, and the
// save replaced every on-disk deploy key with that single entry: one `charly config` erased every
// other deployment the operator had.
func TestMutateDeployRefusesAnUnloadableOverlay(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	ctx := context.Background()
	path, err := kit.DefaultDeployConfigPath(ctx)
	if err != nil {
		t.Fatalf("deploy config path: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	before := []byte("comfyui-cdi:\n    pod:\n        image: comfyui-cdi\nwhisper:\n    pod:\n        image: whisper\n")
	if err := os.WriteFile(path, before, 0o644); err != nil {
		t.Fatal(err)
	}
	unloadableOverlay(t)

	mutated := false
	_, err = mutateDeploy(ctx, nil, "charly config", func(dc *deploykit.DeployConfig) (bool, error) {
		mutated = true
		dc.Deploy["check-pod-overlay"] = deploykit.DeployNode{}
		return true, nil
	})
	if err == nil || !strings.Contains(err.Error(), "does not load") {
		t.Fatalf("a write over an unloadable overlay must refuse naming the load failure, got %v", err)
	}
	if mutated {
		t.Errorf("the mutation ran against a config the overlay read could not produce")
	}
	after, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(after) != string(before) {
		t.Errorf("the overlay changed on a refused write:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// The fail-safe re-read SaveDeployConfig checks before it replaces the deploy keys is
// deployConfigReader. It must report the load failure, not degrade to (nil, nil): a nil re-read
// makes the sdk skip the guard (`if onDisk != nil`). The read-only loadDeploy keeps degrading.
func TestDeployConfigReaderReportsAnUnloadableOverlay(t *testing.T) {
	unloadableOverlay(t)
	ctx := context.Background()
	if dc, err := deployConfigReader(ctx, nil)(); err == nil || dc != nil {
		t.Fatalf("the write guard's reader must surface the load failure, got dc=%v err=%v", dc, err)
	}
	if dc, err := loadDeploy(ctx, nil, "test read"); err != nil || dc != nil {
		t.Fatalf("the read-only loadDeploy still degrades to (nil, nil), got dc=%v err=%v", dc, err)
	}
}

// noLoaderExecutorClient answers every HostBuild with an error, so deployMarshalNode's
// fetchLoaderPrimaries degrades to nil Primaries; nothing else is reachable on this path.
type noLoaderExecutorClient struct{ pb.ExecutorServiceClient }

func (noLoaderExecutorClient) HostBuild(context.Context, *pb.HostBuildRequest, ...grpc.CallOption) (*pb.HostBuildReply, error) {
	return nil, errors.New("no host loader in this test")
}

// The deploy-state write (deploySaveState → deploykit.SaveDeployState) is a write path of its own,
// best-effort (it warns instead of returning an error). Over an overlay that exists but does not
// load it must still write NOTHING: SaveDeployState's cycle read is the strict loadDeployForWrite,
// so the cycle stops at the read and the file stays byte-identical (opencharly/plugin-deploy-pod#137).
func TestDeploySaveStateLeavesAnUnloadableOverlayUntouched(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	ctx := context.Background()
	path, err := kit.DefaultDeployConfigPath(ctx)
	if err != nil {
		t.Fatalf("deploy config path: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	before := []byte("comfyui-cdi:\n    pod:\n        image: comfyui-cdi\nwhisper:\n    pod:\n        image: whisper\n")
	if err := os.WriteFile(path, before, 0o644); err != nil {
		t.Fatal(err)
	}
	unloadableOverlay(t)

	ex := sdk.NewInProcExecutor(noLoaderExecutorClient{})
	deploySaveState(ctx, ex, "check-pod-overlay", "", spec.SaveDeployStateInput{Box: "check-pod-overlay", Target: "pod"})

	after, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(after) != string(before) {
		t.Errorf("the deploy-state write changed an overlay that does not load:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}
