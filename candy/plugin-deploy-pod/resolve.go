package deploypod

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// resolve.go — the P13-KERNEL step-4(ii) direction-flip: the pod START/STOP plan resolution
// (formerly charly-core's pod_lifecycle_resolve.go resolvePodStartPlan/resolvePodStartQuadlet/
// resolvePodStartDirect/resolvePodStopPlan/resolvePodRuntimeImage) moved here VERBATIM — same
// sequencing, same argv-building logic (byte-diff gated against the pre-move source). The plugin
// self-resolves using #PodStartOpts/#PodStopOpts + the deploy key (box/instance, threaded via
// lifecycleParams.Name), calling back the narrow "pod-config-*" seams for host/loader/registry-
// coupled sub-steps (image ensure, device detection, deploy-config load, box-engine lookup, the
// enc-ensure/enc-unmount/container-tunnel credential/registry-coupled bundles).

// resolvePodStartPlan builds the pod START plan. The run mode is the runtime's resolved one:
// quadlet threads the systemd unit name, systemd-unit threads the engine-emitted service, and
// direct threads the engine `start_plan` argv.
//
// It also returns the SELECTION the plan was built from, so a caller that has to clean up a
// failed start can address the SAME engine target (address/namespace) the launch used, without
// re-deriving it.
func resolvePodStartPlan(ctx context.Context, ex *sdk.Executor, box, instance string, opts spec.PodStartOpts) (*spec.PodLifecyclePlan, podSelection, error) {
	rt, err := kit.ResolveRuntime()
	if err != nil {
		return nil, podSelection{}, err
	}
	// The mode this deploy starts under is the SELECTED engine's, not the host-wide
	// engine.run's. Resolve the selection BEFORE the mode switch; otherwise a
	// `pod:` + `engine: containerd` deploy on a podman-default host is started through the
	// quadlet branch and fails "not configured" (or, worse, starts a unit for the wrong
	// engine). The branch bodies resolve the selection again against the effective rt.
	dc, err := loadDeploy(ctx, ex, "charly start")
	if err != nil {
		return nil, podSelection{}, err
	}
	sel, err := resolvePodSelectionFromConfig(dc, box, instance, rt)
	if err != nil {
		return nil, podSelection{}, err
	}
	rt = runtimeForSelection(rt, sel)
	switch rt.RunMode {
	case "quadlet":
		return resolvePodStartQuadlet(ctx, ex, box, instance, rt)
	case "systemd-unit":
		return resolvePodStartSystemdUnit(ctx, ex, box, instance, rt)
	default:
		return resolvePodStartDirect(ctx, ex, box, instance, rt, opts)
	}
}

// resolvePodStartSystemdUnit resolves the systemd-unit-mode start plan: the engine's emitted
// .service (unit_emit) is started with `systemctl --user start <svc>`, exactly like the quadlet
// path starts podman's generated unit. The unit file's existence is the "configured" signal.
func resolvePodStartSystemdUnit(ctx context.Context, ex *sdk.Executor, box, instance string, rt *kit.ResolvedRuntime) (*spec.PodLifecyclePlan, podSelection, error) {
	dc, err := loadDeploy(ctx, ex, "charly start")
	if err != nil {
		return nil, podSelection{}, err
	}
	sel, err := resolvePodSelectionFromConfig(dc, box, instance, rt)
	if err != nil {
		return nil, podSelection{}, err
	}
	// The rootful refusal stays FIRST (as it was): the operator gets the reason they cannot
	// run this deployment, not a secondary "not configured".
	if rootfulUnsupported(sel.Target, rt.RunMode) {
		return nil, podSelection{}, rootfulRefusal(sel.Engine, rt.RunMode)
	}
	svc := kit.ServiceNameInstance(box, instance)
	svcDir, err := kit.SystemdUserDir()
	if err != nil {
		return nil, podSelection{}, err
	}
	if _, err := os.Stat(filepath.Join(svcDir, svc)); err != nil {
		if os.IsNotExist(err) {
			return nil, podSelection{}, fmt.Errorf("not configured; run 'charly config %s' first", box)
		}
		return nil, podSelection{}, err
	}
	plan := &spec.PodLifecyclePlan{
		Mode:          "systemd-unit",
		SvcName:       svc,
		ContainerName: kit.ContainerNameInstance(box, instance),
		EngineBin:     sel.binary(),
	}
	encJSON, err := resolvePodEncEnsurePlan(ctx, ex, box, instance, false)
	if err != nil {
		return nil, podSelection{}, err
	}
	plan.Enc = encJSON
	plan.Tunnel = resolvePodTunnelPlan(dc, box, instance)
	return plan, sel, nil
}

// resolvePodStartQuadlet resolves the quadlet-mode start plan (the deployed/bed path): the plugin
// runs `systemctl --user start <svc>` (or `<engine> start <ctr>` through the plan's resolved
// engine binary for a direct-deploy marker) + mounts encrypted volumes.
func resolvePodStartQuadlet(ctx context.Context, ex *sdk.Executor, box, instance string, rt *kit.ResolvedRuntime) (*spec.PodLifecyclePlan, podSelection, error) {
	exists, err := kit.QuadletExistsInstance(box, instance)
	if err != nil {
		return nil, podSelection{}, err
	}
	directDeploy := !exists && IsDirectDeploy(box, instance)
	if !exists && !directDeploy {
		return nil, podSelection{}, fmt.Errorf("not configured; run 'charly config %s' first", box)
	}
	dc, err := loadDeploy(ctx, ex, "charly start")
	if err != nil {
		return nil, podSelection{}, err
	}
	sel, err := resolvePodSelectionFromConfig(dc, box, instance, rt)
	if err != nil {
		return nil, podSelection{}, err
	}
	plan := &spec.PodLifecyclePlan{
		Mode:          "quadlet",
		SvcName:       kit.ServiceNameInstance(box, instance),
		ContainerName: kit.ContainerNameInstance(box, instance),
		DirectDeploy:  directDeploy,
		EngineBin:     sel.binary(),
	}
	if err := leaseStartPlan(ctx, ex, box, instance, rt, plan); err != nil {
		return nil, podSelection{}, err
	}
	// Encrypted-volume mounts are skipped in direct-deploy mode (those require systemd-run --scope).
	if !directDeploy {
		encJSON, err := resolvePodEncEnsurePlan(ctx, ex, box, instance, false)
		if err != nil {
			return nil, podSelection{}, err
		}
		plan.Enc = encJSON
	}
	plan.Tunnel = resolvePodTunnelPlan(dc, box, instance)
	return plan, sel, nil
}

// podRuntimeImage is the resolved pod image context shared by the start-plan resolver and the F12
// shell resolver (R3): the runtime-detected devices, the GRANT their declared need earns, the
// RESOLVED selection (engine + target), the image ref + baked metadata, the per-host deploy
// config, and the resolved volume backing.
type podRuntimeImage struct {
	detected   spec.DetectedDevices
	grant      deviceGrant
	sel        podSelection
	imageRef   string
	meta       *spec.BoxMetadata
	dc         *deploykit.DeployConfig
	volumes    []deploykit.VolumeMount
	bindMounts []deploykit.ResolvedBindMount
	// mountArgs are the rendered `source:target[:opts]` values of the deployment's `mount:` map
	// (D-VOL-2), the extra-mount channel the launch argv emits beside the label volumes.
	mountArgs []string
	// leaseLocks are the lease files a launch of this image holds (D-VOL-6).
	leaseLocks []string
	// fill are the mounts whose rows run in the deployment, once its container is up.
	fill []spec.MountFill
	// encryptedDirs are the plaintext directories of the map's encrypted entries.
	encryptedDirs []string
}

// resolvePodRuntimeImage resolves the pod's runtime image context — the identical HEAD both
// resolvePodStartDirect (`charly start` direct-mode) and resolvePodShellPlan (`charly shell`)
// compute: device detection + CDI, the deploy overlay, the image ref, and the volume backing.
// It loads the overlay and resolves the selection once, then hands both to
// resolvePodRuntimeImageWith.
func resolvePodRuntimeImage(ctx context.Context, ex *sdk.Executor, box, instance, tag string, rt *kit.ResolvedRuntime, noAutoDetect bool, volumeFlag, bind []string) (*podRuntimeImage, error) {
	dc, err := loadDeploy(ctx, ex, "charly pod runtime image")
	if err != nil {
		return nil, err
	}
	sel, err := resolvePodSelectionFromConfig(dc, box, instance, rt)
	if err != nil {
		return nil, err
	}
	return resolvePodRuntimeImageWith(ctx, ex, box, instance, tag, rt, dc, sel, noAutoDetect, volumeFlag, bind)
}

// resolvePodRuntimeImageWith resolves the image context against an already-loaded overlay and an
// already-resolved selection, so a caller that must refuse a rootful target BEFORE any image
// work does not pay a second overlay read.
func resolvePodRuntimeImageWith(ctx context.Context, ex *sdk.Executor, box, instance, tag string, rt *kit.ResolvedRuntime, dc *deploykit.DeployConfig, sel podSelection, noAutoDetect bool, volumeFlag, bind []string) (*podRuntimeImage, error) {
	// Device detection runs plugin-side (detect_devices.go — the relocated
	// "pod-config-detect-devices" seam). It receives the RESOLVED engine, so the CDI ensure
	// leg fires for the engine that will actually launch the container.
	detected, detectionAnswered := detectDevices(ctx, ex, noAutoDetect, string(sel.Engine))

	_, imageRef, err := resolveDeployRefLocal(ctx, ex, box, instance, tag, "")
	if err != nil {
		return nil, err
	}
	if err := ensureImagePresent(ctx, ex, imageRef, sel.Target, box); err != nil {
		return nil, err
	}
	metaPtr, err := deploykit.ExtractMetadata(string(sel.Engine), imageRef)
	if err != nil {
		return nil, err
	}
	if metaPtr == nil {
		return nil, fmt.Errorf("image %s has no embedded metadata; rebuild with latest charly", imageRef)
	}
	meta := *metaPtr
	if dc != nil {
		deploykit.MergeDeployOntoMetadata(&meta, dc, box, instance)
	}
	// The grant comes from the deployment's DECLARED need (D-HW-1, D-CAP-6); detection only
	// answers whether the host can grant it (D-HW-3).
	grant, err := hostDeviceGrant(&meta.Need, detected, detectionAnswered)
	if err != nil {
		return nil, err
	}

	// A failed project load is an error, never an empty project: the mounts' box chain would read
	// nothing and refuse a declared mount point as "no guest path".
	uf, _, err := loadProjectUnified(ctx, ex, box)
	if err != nil {
		return nil, fmt.Errorf("loading the project for deploy %q: %w", box, err)
	}
	dv, err := resolveDirectVolumes(ctx, ex, dc, uf, box, instance, &meta, rt, volumeFlag, bind, &boxSeed{Engine: string(sel.Engine), ImageRef: imageRef, Meta: &meta})
	if err != nil {
		return nil, err
	}
	// imageRef came from resolveDeployRefLocal, which already applies the box→image naming rule
	// (registry → leaf) before the existence check — the ONE place the ref is composed. The
	// former re-resolve-on-meta.Registry branch was a second naming rule applied after the fact.
	return &podRuntimeImage{detected: detected, grant: grant, sel: sel, imageRef: imageRef, meta: &meta, dc: dc, volumes: dv.volumes, bindMounts: dv.bindMounts, mountArgs: dv.mountArgs, encryptedDirs: dv.encryptedDirs, leaseLocks: dv.leaseLocks, fill: dv.fill}, nil
}

// directVolumes is what a directly launched pod mounts: the label volumes the map leaves to the
// image, and the map's rendered values with the plaintext directories of its encrypted entries.
type directVolumes struct {
	volumes       []deploykit.VolumeMount
	bindMounts    []deploykit.ResolvedBindMount
	mountArgs     []string
	encryptedDirs []string
	leaseLocks    []string
	fill          []spec.MountFill
}

// verifyEncryptedMounted refuses a launch that would bind an encrypted mount's plaintext
// directory while it is not mounted: the container would write plaintext beside the cipher.
func (d *directVolumes) verifyEncryptedMounted(box string) error {
	for _, dir := range d.encryptedDirs {
		if !deploykit.IsEncryptedMounted(dir) {
			return fmt.Errorf("encrypted mount %s is not mounted; run 'charly config mount %s' first", dir, box)
		}
	}
	return nil
}

// resolveDirectVolumes resolves what a directly launched pod mounts, through the one surface
// `charly config` uses: the deployment's `mount:` map (D-VOL-2) with the command-line placements
// layered over it per key (DESIGN §14.5), rendered as the `source:target[:opts]` values the launch
// argv carries; the leases are held while the map resolves and the fills complete before the
// container starts. A guest path has one mount, so the image label's volumes enter only where the
// map renders nothing, placed by the per-host record's own `volume:` list. The rows that run in
// the deployment are returned in `fill`, for the launch that starts the container to run.
func resolveDirectVolumes(ctx context.Context, ex *sdk.Executor, dc *deploykit.DeployConfig, uf *spec.UnifiedFile, box, instance string, meta *spec.BoxMetadata, rt *kit.ResolvedRuntime, volumeFlag, bind []string, seed *boxSeed) (*directVolumes, error) {
	placements, err := mountPlacements(volumeFlag, bind, nil, box)
	if err != nil {
		return nil, err
	}
	mounts, err := resolveDeployMountsForConfig(ctx, ex, dc, uf, box, instance, meta.Home, false, placements, seed)
	if err != nil {
		return nil, err
	}
	defer mounts.release()
	var deployVolumes []spec.DeployVolume
	if dc != nil {
		if overlay, ok := dc.Lookup(box, instance); ok {
			deployVolumes = overlay.Volume
		}
	}
	volumes, bindMounts, err := resolveDeployVolumeBacking(meta.Box, box, instance, withoutMountedPaths(meta.Volume, mounts, meta.Home), deployVolumes, rt.EncryptedStoragePath, rt.VolumesPath)
	if err != nil {
		return nil, err
	}
	return &directVolumes{volumes: volumes, bindMounts: bindMounts, mountArgs: mounts.args, encryptedDirs: mounts.encryptedDirs, leaseLocks: mounts.leaseLocks, fill: mounts.fill}, nil
}

// resolvePodStartDirect resolves the direct-mode (non-unit) start plan: the launch argv the
// plugin execs, built by the engine `start_plan` body. It returns RunArgv = buildStartArgs(…)
// instead of running it, and threads the enc-ensure + tunnel legs. The sidecar-in-direct-mode
// rejection is preserved (sidecars require a unit run mode).
func resolvePodStartDirect(ctx context.Context, ex *sdk.Executor, box, instance string, rt *kit.ResolvedRuntime, opts spec.PodStartOpts) (*spec.PodLifecyclePlan, podSelection, error) {
	dc, err := loadDeploy(ctx, ex, "charly start")
	if err != nil {
		return nil, podSelection{}, err
	}
	sel, err := resolvePodSelectionFromConfig(dc, box, instance, rt)
	if err != nil {
		return nil, podSelection{}, err
	}
	if rootfulUnsupported(sel.Target, rt.RunMode) {
		return nil, podSelection{}, rootfulRefusal(sel.Engine, rt.RunMode)
	}
	// The direct launch argv names a runtime handler too; refuse a handler this venue cannot
	// launch BEFORE any image/volume work, exactly as the config path does.
	if err := ensureVenueRuntimeHandler(sel.Engine); err != nil {
		return nil, podSelection{}, err
	}
	img, err := resolvePodRuntimeImageWith(ctx, ex, box, instance, "", rt, dc, sel, opts.NoAutoDetect, opts.VolumeFlag, opts.Bind)
	if err != nil {
		return nil, podSelection{}, err
	}
	grant, imageRef, meta := img.grant, img.imageRef, img.meta
	volumes, bindMounts := img.volumes, img.bindMounts

	if dc != nil {
		if overlay, ok := dc.Lookup(box, instance); ok && len(overlay.Sidecar) > 0 {
			return nil, podSelection{}, fmt.Errorf("image %s has sidecars configured in charly.yml; use 'charly config %s && charly start %s' (sidecars require quadlet mode)", box, box, box)
		}
	}

	uid, gid, home := meta.UID, meta.GID, meta.Home
	security := meta.Security
	security.Mounts = append(withoutRendered(security.Mounts, &deployMounts{args: img.mountArgs}), img.mountArgs...)
	network := meta.Network
	entrypoint := kit.ResolveEntrypointFromMeta(meta)

	encJSON, err := resolvePodEncEnsurePlan(ctx, ex, box, instance, false)
	if err != nil {
		return nil, podSelection{}, err
	}
	if err := deploykit.VerifyBindMounts(bindMounts, box); err != nil {
		return nil, podSelection{}, err
	}

	deployEnv := meta.Env
	startCtrName := kit.ContainerNameInstance(box, instance)
	startAccepted := deploykit.AcceptedEnvSet(meta.EnvAccept, meta.EnvRequire)
	var startGlobalEnv []string
	if dc != nil {
		startGlobalEnv = deploykit.GlobalEnvForImage(dc, spec.DeployKey(box, instance), startCtrName, startAccepted)
	}
	envVars, err := kit.ResolveEnvVars(startGlobalEnv, deployEnv, "", workspaceBindHost(bindMounts), opts.EnvFile, opts.Env)
	if err != nil {
		return nil, podSelection{}, err
	}

	if !security.Privileged {
		security.Devices = deploykit.AppendUnique(security.Devices, grant.Devices...)
	}

	resolvedNetwork, netErr := kit.ResolveNetwork(network, string(sel.Engine))
	if netErr != nil {
		return nil, podSelection{}, netErr
	}

	// The deployment's realized publications (D-PUB-3): reused as recorded, resolved through the
	// one resolver only when `--publish` asks for a change or nothing is recorded yet.
	key := spec.DeployKey(box, instance)
	var realized map[string]spec.PublicationRecord
	if dc != nil {
		realized = dc.Deploy[key].Publication
	}
	if len(opts.Publish) > 0 || len(realized) == 0 {
		if realized, err = resolveDeployPublications(ctx, ex, &dc, box, instance, meta, opts.Publish); err != nil {
			return nil, podSelection{}, err
		}
		if len(opts.Publish) > 0 {
			deploySaveState(ctx, ex, box, instance, spec.SaveDeployStateInput{Publish: opts.Publish})
		}
	}
	ports := kit.PublishMappings(meta.Endpoint, realized)
	if conflicts := kit.CheckPortAvailability(ports, rt.BindAddress, string(sel.Engine)); len(conflicts) > 0 {
		return nil, podSelection{}, fmt.Errorf("port conflicts detected:%s", kit.FormatPortConflicts(conflicts, box))
	}

	var deployBox *spec.DeployNode
	if dc != nil {
		if overlay, ok := dc.Lookup(box, instance); ok {
			deployBox = &overlay
		}
	}
	agentFwd := kit.ResolveAgentForwarding(rt, deployBox, home)
	for _, v := range agentFwd.Volumes {
		security.Mounts = deploykit.AppendUnique(security.Mounts, v)
	}
	envVars = append(envVars, agentFwd.Env...)

	name := kit.ContainerNameInstance(box, instance)
	workDir := deploykit.ResolveWorkingDir(volumes, bindMounts, home, box, instance)
	argv, err := buildStartArgs(sel, imageRef, uid, gid, ports, name, volumes, bindMounts, grant.NVIDIA, rt.BindAddress, envVars, security, entrypoint, workDir, resolvedNetwork)
	if err != nil {
		return nil, podSelection{}, err
	}

	tunnel := resolvePodTunnelPlan(dc, box, instance)

	// A direct launch has no unit to run the fill: it writes the plan `charly start` runs once the
	// container is up, whether or not `charly config` ran before.
	if _, _, err := writeMountFill(box, instance, img.fill); err != nil {
		return nil, podSelection{}, err
	}

	exists, err := directContainerExists(ctx, ex, sel, name)
	if err != nil {
		return nil, podSelection{}, err
	}
	return &spec.PodLifecyclePlan{
		Mode: "direct", ContainerName: name, RunArgv: directStartRunArgv(argv, sel, box, instance, name, img.leaseLocks, exists), EngineBin: sel.binary(),
		Enc: encJSON, Tunnel: tunnel,
	}, sel, nil
}

// directContainerExists reports whether a container named name already exists on the venue. The
// probe runs the engine's `inspect` under a shell that always exits 0 and prints present or
// absent, so an unreadable answer is an error, never read as absence.
func directContainerExists(ctx context.Context, ex venueExecutor, sel podSelection, name string) (bool, error) {
	inspect := prependEngineGlobalArgs(sel.Target, []string{sel.binary(), "inspect", "--format", "{{.Id}}", name})
	out, err := ex.VenueCapture(ctx, "if "+shellJoin(inspect)+" >/dev/null 2>&1; then echo present; else echo absent; fi")
	if err != nil {
		return false, fmt.Errorf("probe container %s: %w", name, err)
	}
	switch strings.TrimSpace(out) {
	case "present":
		return true, nil
	case "absent":
		return false, nil
	}
	return false, fmt.Errorf("probe container %s: unexpected answer %q", name, strings.TrimSpace(out))
}

// directStartRunArgv returns the argv a direct-mode start runs, under the deployment's exclusive
// volume leases: when the named container already exists — what `charly stop` leaves behind — the
// existing container is started with `<engine> start <name>` instead of launching a second one
// under the same name; otherwise the resolved launch argv runs.
func directStartRunArgv(runArgv []string, sel podSelection, box, instance, name string, leaseLocks []string, exists bool) []string {
	argv := runArgv
	if exists {
		argv = prependEngineGlobalArgs(sel.Target, []string{sel.binary(), "start", name})
	}
	return leasedRun(box, instance, leaseLocks, sel.binary(), argv)
}

// resolvePodStopPlan builds the pod STOP plan.
func resolvePodStopPlan(ctx context.Context, ex *sdk.Executor, box, instance string, unmount bool) (*spec.PodLifecyclePlan, error) {
	rt, err := kit.ResolveRuntime()
	if err != nil {
		return nil, err
	}
	quadletActive, _ := kit.QuadletExistsInstance(box, instance)
	dc, err := loadDeploy(ctx, ex, "charly stop")
	if err != nil {
		return nil, err
	}
	sel, err := resolvePodSelectionFromConfig(dc, box, instance, rt)
	if err != nil {
		return nil, err
	}
	plan := &spec.PodLifecyclePlan{
		ContainerName: kit.ContainerNameInstance(box, instance),
		SvcName:       kit.ServiceNameInstance(box, instance),
		EngineBin:     sel.binary(),
		Unmount:       unmount,
		Tunnel:        resolvePodTunnelPlan(dc, box, instance),
	}
	if rt.RunMode == "systemd-unit" {
		plan.Mode = "systemd-unit"
	} else if quadletActive {
		plan.Mode = "quadlet"
	} else {
		plan.Mode = "direct"
	}
	if unmount {
		encJSON, err := resolvePodEncUnmountPlan(ctx, ex, box, instance)
		if err != nil {
			return nil, err
		}
		plan.Enc = encJSON
	}
	return plan, nil
}
