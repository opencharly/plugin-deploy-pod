package deploypod

// config_setup_stubs_test.go — the overlay-write stub the config tests share. The #55 coneC-dsh
// seam-collapse moved the per-host overlay write PLUGIN-SIDE (deploykit.SaveDeployConfig over the
// loader-threaded Primaries leg), so a unit test must NOT drive the real write (it would touch the
// operator's real ~/.config/charly/charly.yml). `called` records whether the persist fired and
// `lastDC` captures the config it ran against; `disk` is the fake on-disk overlay the locked
// read-modify-write cycle reads and writes, so successive calls accumulate as two concurrent
// charly processes do.

import (
	"context"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/spec"
	"google.golang.org/grpc"
)

// fakeVolumeExecutorServiceClient is a minimal pb.ExecutorServiceClient sentinel for the config
// tests: HostBuild is NEVER called on the volume path under test, so the fake exists only as a
// panic-on-unexpected sentinel — a future change that routes a leg back through HostBuild without
// stubbing it trips the test rather than touching the operator's real per-host overlay.
type fakeVolumeExecutorServiceClient struct {
	pb.ExecutorServiceClient
	calls []string
}

func (f *fakeVolumeExecutorServiceClient) HostBuild(_ context.Context, in *pb.HostBuildRequest, _ ...grpc.CallOption) (*pb.HostBuildReply, error) {
	f.calls = append(f.calls, in.GetKind())
	panic("fakeVolumeExecutorServiceClient: unexpected HostBuild kind " + in.GetKind() + " — the volume path reaches no HostBuild leg")
}

type saveDeployStub struct {
	called bool
	lastDC *deploykit.DeployConfig
	disk   *deploykit.DeployConfig
}

func (s *saveDeployStub) install(t *testing.T) {
	t.Helper()
	origSave, origMutate := saveDeploy, mutateDeploy
	saveDeploy = func(_ context.Context, _ *sdk.Executor, dc *deploykit.DeployConfig) error {
		s.called = true
		s.lastDC = dc
		return nil
	}
	mutateDeploy = func(_ context.Context, _ *sdk.Executor, _ string, mutate deploykit.DeployConfigMutator) (*deploykit.DeployConfig, error) {
		if s.disk == nil {
			s.disk = &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{}}
		}
		changed, err := mutate(s.disk)
		if err != nil {
			return s.disk, err
		}
		if changed {
			s.called = true
			s.lastDC = s.disk
		}
		return s.disk, nil
	}
	t.Cleanup(func() { saveDeploy, mutateDeploy = origSave, origMutate })
}
