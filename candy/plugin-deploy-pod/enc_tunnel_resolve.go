package deploypod

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/spec/spec"
)

// enc_tunnel_resolve.go — the pod START/STOP plan resolvers' enc-ensure/enc-unmount/tunnel legs,
// relocated from charly/pod_lifecycle_resolve.go (wave γ, extending the ALREADY-LIVE InvokeProvider
// pattern lifecycle.go proves for the enc/tunnel EXECUTION legs — resolve.go's callers already do
// `exec.InvokeProvider(ctx, "verb", "enc"/"tunnel", …)` with the plan THIS file now builds locally
// instead of fetching it from three narrow core seams).
//
// The former "pod-config-enc-ensure-plan" / "pod-config-enc-unmount-plan" /
// "pod-config-container-tunnel" HostBuild seams are RETIRED here — every caller in resolve.go now
// builds its own plan via deploykit.EncPlanForConfig over the merged deploy tree (loadEncDeployConfig),
// never the bare deploykit.LoadDeployConfig()/LoadDeployConfigForRead() a plugin cannot safely reach
// (the DeployStateHost placement-dependency class). The credential touch (enc-ensure's passphrase resolution) dispatches
// verb:credential via the SHARED deploykit.CredentialAccessViaExecutor helper (R3 — the ONE
// verb:credential-backed CredentialAccess every deploy-time plugin uses; #55 K4 extracted it from
// this package's former local pluginCredentialAccess copy). The 3 other pre-existing per-candy
// copies migrate onto it via task #86.

// loadEncDeployConfig is the encrypted-volume plan's read: the merged project and per-host deploy
// tree, because a deployment's `mount:` map is authored in the project and the per-host record
// alone names none of its encrypted mounts. A package var so a unit test can stub it.
var loadEncDeployConfig = func(ctx context.Context, ex *sdk.Executor, box, instance string) (*deploykit.DeployConfig, error) {
	dir, err := projectDirFor(ctx, ex, box)
	if err != nil {
		return nil, fmt.Errorf("resolve the project dir for %q: %w", box, err)
	}
	return loaderkit.ResolveMergedDeployConfigViaExecutor(ctx, ex, dir)
}

// podEncPlan is the deployment's encrypted-volume plan, empty when it has no encrypted volume. A
// load or plan error is returned: reading it as "nothing encrypted" would start the container on
// an unmounted plaintext directory.
func podEncPlan(ctx context.Context, ex *sdk.Executor, box, instance, storageDir string) ([]spec.EncVolumePlan, error) {
	dc, err := loadEncDeployConfig(ctx, ex, box, instance)
	if err != nil {
		return nil, fmt.Errorf("reading the encrypted volumes of %s: %w", box, err)
	}
	plan, err := deploykit.EncPlanForConfig(dc, box, instance, "", storageDir)
	if err != nil {
		return nil, fmt.Errorf("planning the encrypted volumes of %s: %w", box, err)
	}
	return plan, nil
}

// resolvePodEncEnsurePlan builds the pre-built spec.EncExecInput (ensure) the caller
// InvokeProviders verb:enc with, or (nil, nil) when no encrypted volume is configured OR every
// one is already mounted (the keyring-resilient fast path).
func resolvePodEncEnsurePlan(ctx context.Context, ex *sdk.Executor, box, instance string, autoGenerate bool) (spec.RawBody, error) {
	plan, err := podEncPlan(ctx, ex, box, instance, box)
	if err != nil || len(plan) == 0 {
		return nil, err
	}
	anyNotReady := false
	for _, m := range plan {
		if !m.Initialized || !m.Mounted {
			anyNotReady = true
			break
		}
	}
	if !anyNotReady {
		return nil, nil
	}
	passphrase, err := deploykit.ResolveEncPassphrase(box, autoGenerate, deploykit.CredentialAccessViaExecutor(ctx, ex))
	if err != nil {
		return nil, fmt.Errorf("resolving enc passphrase for %s: %w", box, err)
	}
	return json.Marshal(spec.EncExecInput{
		Method:     spec.EncMethodEnsure,
		ImageID:    "charly-" + box,
		BoxName:    box,
		Passphrase: passphrase,
		Volumes:    plan,
	})
}

// resolvePodEncUnmountPlan builds the spec.EncExecInput (unmount) the caller InvokeProviders
// verb:enc with on `charly stop --unmount`, or nil when no encrypted volume is configured. No
// credential is touched.
func resolvePodEncUnmountPlan(ctx context.Context, ex *sdk.Executor, box, instance string) (spec.RawBody, error) {
	plan, err := podEncPlan(ctx, ex, box, instance, deploykit.DeployStorageDir(box, instance))
	if err != nil || len(plan) == 0 {
		return nil, err
	}
	return json.Marshal(spec.EncExecInput{
		Method:  spec.EncMethodUnmount,
		ImageID: "charly-" + box,
		BoxName: box,
		Volumes: plan,
	})
}

// resolvePodTunnelPlan resolves the tunnel config (charly.yml-only; labels never carry tunnel) the
// caller starts/stops, or nil when none is configured. Reads the RUNNING container's baked image
// ref (registry/podman-store coupled — genuinely host-only, but the plugin already drives podman
// directly elsewhere in this package). Direct port of charly/pod_lifecycle_resolve.go's
// resolvePodTunnel; dc is the caller's already-loaded per-host config.
func resolvePodTunnelPlan(dc *deploykit.DeployConfig, box, instance string) *spec.TunnelConfig {
	rt, err := kit.ResolveRuntime()
	if err != nil {
		return nil
	}
	sel, err := resolvePodSelectionFromConfig(dc, box, instance, rt)
	if err != nil {
		return nil
	}
	engine := string(sel.Engine)
	ctrName := kit.ContainerNameInstance(box, instance)
	imageRef := kit.ContainerImage(engine, ctrName)
	if imageRef == "" {
		return nil
	}
	meta, err := deploykit.ExtractMetadata(engine, imageRef)
	if err != nil || meta == nil {
		return nil
	}
	return podTunnelConfig(meta, dc, box, instance)
}

// podTunnelConfig builds a deployment's tunnel config from its box metadata, merged with the
// per-host deploy entry. The tunnel's backends are the deployment's realized publications
// (D-PUB-3, recorded in state): each scope port names a guest endpoint port, served on that
// endpoint's published host port. Nil when the deployment has no tunnel.
func podTunnelConfig(meta *spec.BoxMetadata, dc *deploykit.DeployConfig, box, instance string) *spec.TunnelConfig {
	if dc != nil {
		deploykit.MergeDeployOntoMetadata(meta, dc, box, instance)
	}
	if meta.Tunnel == nil {
		return nil
	}
	entry, _ := dc.Lookup(box, instance)
	return deploykit.TunnelConfigFromMetadata(meta, entry.Publication)
}
