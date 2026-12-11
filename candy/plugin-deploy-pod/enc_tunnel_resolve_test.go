package deploypod

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// enc_tunnel_resolve_test.go — unit coverage for the wave γ port of
// charly/pod_lifecycle_resolve.go's resolvePodEncEnsure/resolvePodEncUnmount/resolvePodTunnel.
// The enc plan resolvers read through the package var loadEncDeployConfig, which these tests swap
// for a Go-constructed *deploykit.DeployConfig, so no fake executor is needed for the
// no-executor-touching paths (resolvePodEncUnmountPlan, resolvePodTunnelPlan). resolvePodEncEnsurePlan's
// credential-touching path is exercised only via its fast-path short-circuit here (same shape as
// candy/plugin-pod/enc_cmd_test.go's TestPluginEncMount_ShortCircuit_AllMounted) — the
// passphrase-resolution branch needs a live reverse channel, proven only by a real R10 bed run.

func testTunnelDeployConfig(dir string) *deploykit.DeployConfig {
	return &deploykit.DeployConfig{
		Deploy: map[string]deploykit.DeployNode{
			"testimg": {
				Image: "testimg",
				Volume: []spec.DeployVolume{
					{Name: "vol-a", Type: "encrypted", Host: filepath.Join(dir, "vol-a")},
					{Name: "vol-b", Type: "encrypted", Host: filepath.Join(dir, "vol-b")},
				},
			},
		},
	}
}

// stubEncDeployConfig replaces the merged-tree read for the duration of a test.
func stubEncDeployConfig(t *testing.T, dc *deploykit.DeployConfig, loadErr error) {
	t.Helper()
	orig := loadEncDeployConfig
	t.Cleanup(func() { loadEncDeployConfig = orig })
	loadEncDeployConfig = func(context.Context, *sdk.Executor, string, string) (*deploykit.DeployConfig, error) {
		return dc, loadErr
	}
}

// A failed read is an error, never "nothing is encrypted": the container would otherwise start on
// an unmounted plaintext directory.
func TestResolvePodEncPlans_LoadErrorIsReturned(t *testing.T) {
	stubEncDeployConfig(t, nil, errors.New("project does not load"))
	if _, err := resolvePodEncEnsurePlan(context.Background(), nil, "testimg", "", false); err == nil {
		t.Error("ensure plan: want the load error, got nil")
	}
	if _, err := resolvePodEncUnmountPlan(context.Background(), nil, "testimg", ""); err == nil {
		t.Error("unmount plan: want the load error, got nil")
	}
}

// A project-authored encrypted `mount:` entry is part of the plan.
func TestResolvePodEncUnmountPlan_CoversEncryptedMounts(t *testing.T) {
	t.Setenv("CHARLY_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	stubEncDeployConfig(t, &deploykit.DeployConfig{Deploy: map[string]deploykit.DeployNode{
		"testimg": {Image: "testimg", Mount: map[string]spec.Mount{"secret": {Type: "encrypted", Path: "/secret"}}},
	}}, nil)
	body, err := resolvePodEncUnmountPlan(context.Background(), nil, "testimg", "")
	if err != nil {
		t.Fatalf("resolvePodEncUnmountPlan() error: %v", err)
	}
	var in spec.EncExecInput
	if uerr := json.Unmarshal(body, &in); uerr != nil {
		t.Fatalf("decode plan: %v", uerr)
	}
	if len(in.Volumes) != 1 {
		t.Fatalf("Volumes = %+v, want the one encrypted mount", in.Volumes)
	}
}

func TestResolvePodEncUnmountPlan_NilConfigReturnsNil(t *testing.T) {
	stubEncDeployConfig(t, nil, nil)
	body, err := resolvePodEncUnmountPlan(context.Background(), nil, "testimg", "")
	if err != nil {
		t.Fatalf("resolvePodEncUnmountPlan() error: %v", err)
	}
	if body != nil {
		t.Errorf("resolvePodEncUnmountPlan() = %v, want nil for a nil config", body)
	}
}

func TestResolvePodEncUnmountPlan_NoMatchingEntryReturnsNil(t *testing.T) {
	dc := &deploykit.DeployConfig{Deploy: map[string]deploykit.DeployNode{}}
	stubEncDeployConfig(t, dc, nil)
	body, err := resolvePodEncUnmountPlan(context.Background(), nil, "nonexistent-box", "")
	if err != nil {
		t.Fatalf("resolvePodEncUnmountPlan() error: %v", err)
	}
	if body != nil {
		t.Errorf("resolvePodEncUnmountPlan() = %v, want nil for an unmatched deploy key", body)
	}
}

func TestResolvePodEncUnmountPlan_BuildsPlanForConfiguredVolumes(t *testing.T) {
	origMounted := deploykit.IsEncryptedMounted
	defer func() { deploykit.IsEncryptedMounted = origMounted }()
	deploykit.IsEncryptedMounted = func(string) bool { return true }

	stubEncDeployConfig(t, testTunnelDeployConfig(t.TempDir()), nil)
	body, err := resolvePodEncUnmountPlan(context.Background(), nil, "testimg", "")
	if err != nil {
		t.Fatalf("resolvePodEncUnmountPlan() error: %v", err)
	}
	if len(body) == 0 {
		t.Fatal("resolvePodEncUnmountPlan() = empty, want a non-empty EncExecInput JSON body")
	}
	var in spec.EncExecInput
	if uerr := json.Unmarshal(body, &in); uerr != nil {
		t.Fatalf("decode plan: %v", uerr)
	}
	if in.Method != spec.EncMethodUnmount {
		t.Errorf("Method = %q, want %q", in.Method, spec.EncMethodUnmount)
	}
	if len(in.Volumes) != 2 {
		t.Errorf("Volumes = %d, want 2", len(in.Volumes))
	}
}

// TestResolvePodEncEnsurePlan_ShortCircuit_AllMounted mirrors
// candy/plugin-pod/enc_cmd_test.go's TestPluginEncMount_ShortCircuit_AllMounted: when every
// requested volume is already initialized AND mounted, resolvePodEncEnsurePlan returns (nil, nil)
// WITHOUT ever reaching passphrase resolution — proven by passing a nil executor (any credential
// RPC would error) and asserting a clean nil/nil return rather than an error. Real cipher dirs
// (gocryptfs.conf present) are seeded so Initialized is also true — EncPlanForConfig's
// IsEncryptedInitialized has no test-var override (unlike IsEncryptedMounted), so this is the
// only way to drive BOTH gate flags true.
//
// CAUTION for any future edit here: deploykit.AskPassword's production path
// (systemd-ask-password --timeout=0) BLOCKS INDEFINITELY without a real TTY answer. Never
// construct a test input here that reaches passphrase resolution without either GOCRYPTFS_PASSWORD
// set (safe, returns immediately) or the short-circuit firing (safe, never resolves at all) — a
// "not ready, no env override" test case would hang this entire package's test run.
func TestResolvePodEncEnsurePlan_ShortCircuit_AllMounted(t *testing.T) {
	origMounted := deploykit.IsEncryptedMounted
	defer func() { deploykit.IsEncryptedMounted = origMounted }()
	deploykit.IsEncryptedMounted = func(string) bool { return true }

	dir := t.TempDir()
	dc := testTunnelDeployConfig(dir)
	for _, vol := range []string{"vol-a", "vol-b"} {
		cipherDir := filepath.Join(dir, vol, "cipher")
		if err := os.MkdirAll(cipherDir, 0700); err != nil {
			t.Fatalf("mkdir cipher: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cipherDir, "gocryptfs.conf"), []byte("{}"), 0600); err != nil {
			t.Fatalf("writing gocryptfs.conf: %v", err)
		}
	}

	stubEncDeployConfig(t, dc, nil)
	ctx := context.Background()
	body, err := resolvePodEncEnsurePlan(ctx, nil, "testimg", "", false)
	if err != nil {
		t.Fatalf("resolvePodEncEnsurePlan() error: %v (short-circuit should have skipped passphrase resolution entirely)", err)
	}
	if body != nil {
		t.Errorf("resolvePodEncEnsurePlan() = %v, want nil when every volume is already ready", body)
	}
}

// TestResolvePodEncEnsurePlan_NoVolumesConfiguredReturnsNil covers the "nothing declared" path —
// zero volumes means zero credential touches, regardless of executor.
func TestResolvePodEncEnsurePlan_NoVolumesConfiguredReturnsNil(t *testing.T) {
	dc := &deploykit.DeployConfig{Deploy: map[string]deploykit.DeployNode{}}
	ctx := context.Background()
	stubEncDeployConfig(t, dc, nil)
	body, err := resolvePodEncEnsurePlan(ctx, nil, "nonexistent-box", "", false)
	if err != nil {
		t.Fatalf("resolvePodEncEnsurePlan() error: %v", err)
	}
	if body != nil {
		t.Errorf("resolvePodEncEnsurePlan() = %v, want nil when no encrypted volumes are configured", body)
	}
}

func TestResolvePodTunnelPlan_NoRunningContainerReturnsNil(t *testing.T) {
	tc := resolvePodTunnelPlan(nil, "definitely-not-a-running-container", "")
	if tc != nil {
		t.Errorf("resolvePodTunnelPlan() = %+v, want nil when no container is running", tc)
	}
}

// TestPodTunnelConfigReadsPublications pins that the tunnel's backend is the deployment's RECORDED
// publication (D-PUB-3) for the endpoint its scope names: the scope says 8080 (web's guest port),
// the backend is 41235 (web's published host port). An unpublished deployment tunnels nothing, a
// nil per-host document is safe, and a box without a tunnel has no config.
func TestPodTunnelConfigReadsPublications(t *testing.T) {
	meta := func() *spec.BoxMetadata {
		return &spec.BoxMetadata{
			Box:      "web",
			Tunnel:   &spec.TunnelYAML{Provider: "tailscale", Public: spec.PortScope{Ports: []int{8080}}},
			Endpoint: map[string]spec.Endpoint{"web": {Port: 8080, Protocol: "http"}},
		}
	}
	dc := &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{
		"web": {Publication: map[string]spec.PublicationRecord{"web": {Address: "127.0.0.1", Port: 41235, Mode: "derived"}}},
	}}
	cfg := podTunnelConfig(meta(), dc, "web", "")
	if cfg == nil || len(cfg.Ports) != 1 || cfg.Ports[0].BackendPort != 41235 || !cfg.Ports[0].Public {
		t.Fatalf("podTunnelConfig = %+v, want one public backend on the published port 41235", cfg)
	}
	if cfg := podTunnelConfig(meta(), nil, "web", ""); cfg == nil || len(cfg.Ports) != 0 {
		t.Fatalf("no per-host document: podTunnelConfig = %+v, want a config with no backends", cfg)
	}
	noTunnel := meta()
	noTunnel.Tunnel = nil
	if cfg := podTunnelConfig(noTunnel, dc, "web", ""); cfg != nil {
		t.Fatalf("a box without a tunnel: podTunnelConfig = %+v, want nil", cfg)
	}
}
