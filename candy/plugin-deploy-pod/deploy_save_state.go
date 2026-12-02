package deploypod

import (
	"context"
	"encoding/json"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
	"gopkg.in/yaml.v3"
)

// deploy_save_state.go — the #55 K4 config-write seam-collapse for plugin-deploy-pod: the deploy-state
// WRITE runs PLUGIN-SIDE via deploykit.SaveDeployState directly, instead of over the deleted
// "deploy-config-save-state" host seam. Mirrors candy/plugin-deploy's plugin-side write: Primaries come
// from the GENERIC "loader-threaded" HostBuild leg (the SAME leg plugin-build/-deploy/-vm already call —
// no new seam), and the current-state re-read is the candy's own strict loadDeployForWrite (the cycle-free
// loaderkit.LoadHostDeployConfigViaExecutor read, never degraded for a write), so SaveDeployState no longer needs charly's DeployStateHost registration.

// fetchLoaderPrimaries returns the loader-threaded Primaries DATA snapshot (plugin-verb WORD →
// scalar-sugar primary field) via the generic "loader-threaded" host builder — the SAME map
// candy/plugin-build's resolve fills spec.ResolvedProject.Primaries from. The node-form marshal
// (deploykit.MarshalDeployNode) resugars each plan step with it. A HostBuild failure degrades to
// an empty map (a plan with no plugin-verb sugar marshals identically).
func fetchLoaderPrimaries(ctx context.Context, ex *sdk.Executor) map[string]string {
	out, err := ex.HostBuild(ctx, "loader-threaded", nil)
	if err != nil {
		return nil
	}
	var t spec.Threaded
	if err := json.Unmarshal(out, &t); err != nil {
		return nil
	}
	return t.Primaries
}

// deployMarshalNode builds the per-entry node-form marshal callback deploykit.SaveDeployConfig /
// SaveDeployState / CleanDeployEntry take. It resugars each plan step via the loader-threaded
// Primaries snapshot (fetchLoaderPrimaries) — the SAME registry-derived D-fact the deleted host
// deploy-config-save leg fed to deploykit.MarshalDeployNode via loaderThreaded().Primaries.
// Sourcing Primaries PLUGIN-SIDE is what lets the deploy-state WRITE run here instead of over a
// host seam (#55 coneC-dsh — the pod-config-* seams collapse plugin-side).
func deployMarshalNode(ctx context.Context, ex *sdk.Executor) func(name string, node *deploykit.DeployNode) (*yaml.Node, error) {
	primaries := fetchLoaderPrimaries(ctx, ex)
	return func(_ string, node *deploykit.DeployNode) (*yaml.Node, error) {
		return deploykit.MarshalDeployNode(node, primaries)
	}
}

// deployConfigReader is the loader-backed reader callback deploykit.SaveDeployConfig /
// CleanDeployEntry / SaveVmDeployState take for their load-mutate-save + failsafe re-check — the
// cycle-free loaderkit.LoadHostDeployConfigViaExecutor read, so the write no longer depends on the
// charly-init DeployStateHost package var (#55 coneC-dsh). It is the STRICT read
// (loadDeployForWrite): the fail-safe re-check refuses a write over an overlay that exists but does
// not load only if this reader reports that error (opencharly/plugin-deploy-pod#137).
func deployConfigReader(ctx context.Context, ex *sdk.Executor) func() (*deploykit.DeployConfig, error) {
	return func() (*deploykit.DeployConfig, error) { return loadDeployForWrite(ctx, ex) }
}

// deploySaveState persists a SaveDeployStateInput to the per-host deploy overlay PLUGIN-SIDE. The
// marshal callback resugars via loader-threaded Primaries; the strict reader (loadDeployForWrite)
// supplies the current-state re-read SaveDeployState performs, so the write needs no charly-init
// DeployStateHost and never writes over an overlay that does not load.
// SaveDeployState is best-effort (stderr warnings, no error return) — matching the host-side write it
// replaces (the deleted seam returned nil on success too).
func deploySaveState(ctx context.Context, ex *sdk.Executor, box, instance string, input spec.SaveDeployStateInput) {
	marshalNode := deployMarshalNode(ctx, ex)
	reader := func() (*deploykit.DeployConfig, error) { return loadDeployForWrite(ctx, ex) }
	deploykit.SaveDeployState(box, instance, input, marshalNode, reader, ctx)
}
