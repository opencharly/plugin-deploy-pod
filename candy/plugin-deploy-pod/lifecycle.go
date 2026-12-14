package deploypod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/shellquote"
	"github.com/opencharly/spec/spec"
)

// lifecycle.go — the host-side POD venue lifecycle, externalized out of charly core (M4). The
// generic substrate lifecycle dispatch (now part of the plugin-side deploy target, S3b) Invokes
// these Ops over the reverse channel; the plugin runs
// ON the host but out-of-process, so it reaches the overlay BUILD engine (kept core) via
// HostBuild("overlay") and drives the container lifecycle via HostBuild("cli") — never in-process
// podman/Generator. PrepareVenue builds the overlay + returns a host-local shell venue; Start/Stop/
// Status/Logs/Shell/Rebuild shell to the charly CLI; PostTeardown = `charly remove` + drop overlay.

// lifecycleParams are the common params the host proxy ships for a pod lifecycle Op (image/version
// are passed explicitly so the plugin need not decode the whole DeployNode). Opts is polymorphic
// (LifecycleOpts for PrepareVenue, DeployTargetLogsOpts for Logs, DeployTargetRebuildOpts for
// Rebuild) — decoded per-op.
type lifecycleParams struct {
	Name      string          `json:"name"`
	Dir       string          `json:"dir"`
	Image     string          `json:"image"`
	Version   string          `json:"version"`
	Opts      json.RawMessage `json:"opts"`
	KeepImage bool            `json:"keep_image"`
	EngineBin string          `json:"engine_bin"` // host-resolved container engine binary (PostTeardown)
	Cmd       []string        `json:"cmd"`
	Plan      json.RawMessage `json:"plan"` // host-resolved spec.PodLifecyclePlan (OpStart/OpStop) — the K4 deep-body move
	// Node is the dispatch-merged DeployNode the fleet target marshals as `node`
	// (plugin-fleet/deploy_target.go marshalDeployOpParams). PrepareVenue reads its authored
	// `engine:` selector into the persisted state patch so config/start resolve the engine the
	// deploy was ADDED with (opencharly/charly#1109); the other lifecycle ops ignore it.
	Node *spec.Deploy `json:"node,omitempty"`
}

// isLifecycleOp reports whether op is a substrate-lifecycle Op (vs. the OpExecute deploy walk).
func isLifecycleOp(op string) bool {
	switch op {
	case sdk.OpPrepareVenue, sdk.OpArtifactKey, sdk.OpPostApply, sdk.OpTeardownExecutor,
		sdk.OpPostTeardown, sdk.OpStart, sdk.OpStop, sdk.OpStatus, sdk.OpLogs, sdk.OpShell,
		sdk.OpAttach, sdk.OpRebuild:
		return true
	}
	return false
}

// invokeLifecycle handles a pod substrate-lifecycle Op over the reverse channel.
func invokeLifecycle(ctx context.Context, req *pb.InvokeRequest) (*pb.InvokeReply, error) {
	exec, err := sdk.ExecutorFromInvoke(req.GetExecutorBrokerId())
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod %s: executor: %w", req.GetOp(), err)
	}
	var p lifecycleParams
	if err := json.Unmarshal(req.GetParamsJson(), &p); err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod %s: decode params: %w", req.GetOp(), err)
	}

	switch req.GetOp() {
	case sdk.OpPrepareVenue:
		return podPrepareVenue(ctx, exec, p)
	case sdk.OpStart:
		return podStart(ctx, exec, p)
	case sdk.OpStop:
		return podStop(ctx, exec, p)
	case sdk.OpStatus:
		return podStatus(ctx, exec, p.Name)
	case sdk.OpLogs:
		return podLogs(ctx, exec, p)
	case sdk.OpShell:
		return podExec(ctx, exec, p)
	case sdk.OpAttach:
		return podAttach(ctx, exec, p)
	case sdk.OpRebuild:
		return podRebuild(ctx, exec, p)
	case sdk.OpPostTeardown:
		return podPostTeardown(ctx, exec, p)
	case sdk.OpArtifactKey:
		return marshalReply(map[string]string{"key": ""})
	case sdk.OpPostApply, sdk.OpTeardownExecutor:
		return marshalReply(struct{}{}) // pod: no-op / caller keeps its executor
	}
	return nil, fmt.Errorf("plugin-deploy-pod: unhandled lifecycle op %q", req.GetOp())
}

// checkSkipExit is `charly check`'s "this phase asserted nothing" status — a SKIP recorded as
// a non-result (opencharly/plugin-check#110), never a failed assertion.
const checkSkipExit = 3

// podCli requests the host run `charly <argv>` via the "cli" host-builder.
func podCli(ctx context.Context, exec *sdk.Executor, capture, bestEffort bool, argv ...string) (spec.CliReply, error) {
	reqJSON, err := json.Marshal(spec.CliRequest{Argv: argv, Capture: capture, BestEffort: bestEffort})
	if err != nil {
		return spec.CliReply{}, err
	}
	resJSON, err := exec.HostBuild(ctx, "cli", reqJSON)
	if err != nil {
		return spec.CliReply{}, err
	}
	var r spec.CliReply
	if uerr := json.Unmarshal(resJSON, &r); uerr != nil {
		return spec.CliReply{}, uerr
	}
	if r.Error != "" {
		return r, fmt.Errorf("charly %s: %s", strings.Join(argv, " "), r.Error)
	}
	return r, nil
}

// podStart executes the host-resolved pod START plan (the K4 deep-body move — the former
// podCli("start") `charly start` reentry, now a real in-plugin body): mount encrypted volumes
// (InvokeProvider verb:enc, BEFORE the container so it sees the plaintext), start the container
// (systemctl/podman over the served host executor), then start the tunnel (InvokeProvider
// verb:tunnel, AFTER — best-effort, matching StartCmd). The host RESOLVED the plan (#59 inventory:
// image/metadata/overlay/volumes/env/security/ports/network/buildStartArgs + the enc/tunnel inputs)
// and BRACKETED the arbiter claim around this op (acquire before, release after/on-failure).
func podStart(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	var opts spec.PodStartOpts
	if err := json.Unmarshal(p.Plan, &opts); err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod start: decode opts: %w", err)
	}
	box, instance := spec.ParseDeployKey(p.Name)
	planPtr, sel, err := resolvePodStartPlan(ctx, exec, box, instance, opts)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod start: resolve plan: %w", err)
	}
	plan := *planPtr
	if len(plan.Enc) > 0 {
		if _, err := exec.InvokeProvider(ctx, "verb", "enc", sdk.OpExecute, plan.Enc, nil, sdk.InvokeProviderOpts{}); err != nil {
			return nil, fmt.Errorf("plugin-deploy-pod start: mount encrypted volumes: %w", err)
		}
	}
	if err := podContainerStart(ctx, exec, plan, sel); err != nil {
		return nil, err
	}
	// The start COMMAND returning is not the container being up: systemctl --user start returns
	// once the job is queued, and a created-but-not-running container has an empty mount
	// namespace (start_ready.go, opencharly/charly#1301). Wait for the engine's own state before
	// anything downstream — the declared readiness probe, the tunnel, and the caller — touches a
	// mounted path.
	if err := waitContainerRunning(ctx, exec, p, plan); err != nil {
		return nil, err
	}
	fill, err := startFillArgv(plan.Mode, box, instance)
	if err != nil {
		return nil, err
	}
	if fill != nil {
		if _, err := podCli(ctx, exec, false, false, fill...); err != nil {
			return nil, fmt.Errorf("plugin-deploy-pod start: filling the deployment's volumes: %w", err)
		}
	}
	// The container is up, but supervisord's RUNNING is only the process state: a
	// start wrapper that is still waiting on its database is RUNNING too. Run the
	// deploy's AUTHORED probes.readiness Op before returning, so `charly start` and
	// the `charly start` inside `charly update` both hand back a deployment that
	// accepts work (opencharly/charly#1234).
	if err := waitDeclaredReadiness(ctx, exec, p, plan); err != nil {
		return nil, err
	}
	if plan.Tunnel != nil {
		if err := podTunnelOp(ctx, exec, "start", plan.Tunnel); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: tunnel setup failed: %v\n", err)
		}
	}
	return marshalReply(struct{}{})
}

// podStop executes the host-resolved pod STOP plan (the former podCli("stop") reentry): stop the
// tunnel first (matching StopCmd's tunnel-before-stop), stop the container (systemctl/engine), then
// unmount encrypted volumes if `--unmount` was requested. The arbiter release is bracketed
// host-side by the F6 dispatch (after this op + on the failure path).
func podStop(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	var opts spec.PodStopOpts
	if err := json.Unmarshal(p.Plan, &opts); err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod stop: decode opts: %w", err)
	}
	box, instance := spec.ParseDeployKey(p.Name)
	planPtr, err := resolvePodStopPlan(ctx, exec, box, instance, opts.Unmount)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod stop: resolve plan: %w", err)
	}
	plan := *planPtr
	if plan.Tunnel != nil {
		if err := podTunnelOp(ctx, exec, "stop", plan.Tunnel); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: tunnel teardown failed: %v\n", err)
		}
	}
	if err := podContainerStop(ctx, exec, plan); err != nil {
		return nil, err
	}
	if len(plan.Enc) > 0 {
		if _, err := exec.InvokeProvider(ctx, "verb", "enc", sdk.OpExecute, plan.Enc, nil, sdk.InvokeProviderOpts{}); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: encrypted-volume unmount failed: %v\n", err)
		}
	}
	return marshalReply(struct{}{})
}

// podExec runs a NON-interactive in-container command CAPTURED over the served executor (the K4
// `charly service` move — an in-container init-mgmt exec, `<engine> exec <ctr> <tool> <op> <svc>`,
// which the host resolved into p.Cmd). It returns the combined output + the EXACT exit code as a
// spec.PodExecReply so the host reprints the output (placement-agnostic — an out-of-process plugin's
// stdout is not charly's) and propagates the exit code exactly. Interactive `charly shell` stays a
// CORE command (a host-process TTY that cannot ride Invoke-and-reply — F12/#62), so it never reaches
// here; an empty argv is a defensive error.
func podExec(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	if len(p.Cmd) == 0 {
		return nil, fmt.Errorf("plugin-deploy-pod shell: interactive shell is a core command (F12/#62), not an F6 op")
	}
	stdout, stderr, code, err := exec.RunCapture(ctx, shellJoin(p.Cmd))
	if err != nil && code == 0 {
		return nil, fmt.Errorf("plugin-deploy-pod exec %q: %w", strings.Join(p.Cmd, " "), err)
	}
	return marshalReply(spec.PodExecReply{Output: stdout + stderr, ExitCode: code})
}

// podStartCommand resolves the start command for a plan: direct → the fully-built engine
// argv; direct-deploy marker → `<engine> start <ctr>` through the plan's resolved engine
// binary; a unit run mode (quadlet OR systemd-unit — both are supervised by systemd) →
// `systemctl --user start <svc>`. Explicit on IsUnitRunMode so a new unit mode cannot fall
// into the exec-argv branch, and an unknown mode is refused rather than exec'd as an empty
// argv.
func podStartCommand(plan spec.PodLifecyclePlan) (cmd, label, target string, err error) {
	switch {
	case plan.Mode == "direct":
		return shellJoin(plan.RunArgv), "start (direct)", plan.ContainerName, nil
	case plan.DirectDeploy:
		if plan.EngineBin == "" {
			return "", "", "", fmt.Errorf("direct-deploy start has no engine binary: the plan carries no EngineBin")
		}
		return plan.EngineBin + " start " + shellquote.ShellQuote(plan.ContainerName), "start (direct-deploy)", plan.ContainerName, nil
	case kit.IsUnitRunMode(plan.Mode):
		return "systemctl --user start " + shellquote.ShellQuote(plan.SvcName), "start", plan.SvcName, nil
	default:
		return "", "", "", fmt.Errorf("unsupported pod start run mode %q", plan.Mode)
	}
}

// podContainerStart runs the resolved container start over the served host executor. Mirrors
// StartCmd.runQuadlet / runDirect's exec.
//
// A FAILED start cleans up after itself. The engine creates the container BEFORE it starts
// the task, so a start that dies (a venue whose containerd cannot resolve the runtime
// handler, a missing image at task-create, …) leaves the container CREATED with its name
// held; every retry then fails `name ... already used`, and a unit-mode failure is worse
// because systemd's restart policy keeps re-creating the container. Stop the unit (no
// restart) and remove the partial container through the SAME teardown argv `charly remove`
// uses (engineRemoveArgv), so the next attempt starts from a free name
// (opencharly/plugin-containerd#16). The START error is what the operator sees; a cleanup
// failure is reported beside it, never in place of it.
func podContainerStart(ctx context.Context, ex venueExecutor, plan spec.PodLifecyclePlan, sel podSelection) error {
	cmd, label, target, err := podStartCommand(plan)
	if err != nil {
		return err
	}
	if err := venueRun(ctx, ex, cmd, label, target); err != nil {
		cleanupFailedPodStart(ctx, ex, plan, sel)
		return err
	}
	return nil
}

// cleanupFailedPodStart releases everything a failed start may have left behind: the unit
// (so Restart=always cannot re-create the container) and the container name itself. Both
// are best-effort and each failure is printed with what it means for the next attempt.
func cleanupFailedPodStart(ctx context.Context, ex venueExecutor, plan spec.PodLifecyclePlan, sel podSelection) {
	if kit.IsUnitRunMode(plan.Mode) && !plan.DirectDeploy {
		if err := podContainerStop(ctx, ex, plan); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: after a failed start, could not stop %s (systemd may restart it): %v\n", plan.SvcName, err)
		}
	}
	rm := engineRemoveArgv(sel.Target, plan.ContainerName)
	if err := venueRun(ctx, ex, shellJoin(rm), "remove partial container", plan.ContainerName); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: after a failed start, could not remove the partial container %s (a retry may fail with a name-store error): %v\n", plan.ContainerName, err)
	}
}

// podContainerStop runs the resolved container stop: a unit run mode (quadlet or
// systemd-unit) → `systemctl --user stop <svc>` (always via systemctl so podman-stop +
// Restart=always cannot restart-loop); direct → `<engine> stop <ctr>`.
func podContainerStop(ctx context.Context, ex venueExecutor, plan spec.PodLifecyclePlan) error {
	if kit.IsUnitRunMode(plan.Mode) {
		return venueRun(ctx, ex, "systemctl --user stop "+shellquote.ShellQuote(plan.SvcName), "stop", plan.SvcName)
	}
	return venueRun(ctx, ex, plan.EngineBin+" stop "+shellquote.ShellQuote(plan.ContainerName), "stop", plan.ContainerName)
}

// podTunnelOp composes verb:tunnel over InvokeProvider with the {plugin_input:{method,config}}
// envelope verb:tunnel decodes — the SAME envelope shape candy/plugin-pod's podTunnelStop
// (remove_tunnel.go) uses for the `charly remove` teardown leg (R3, Cutover B unit 2). Also
// decodes the reply's business-level Error field (R1 fix, Cutover B unit 2: InvokeProvider itself
// only surfaces RPC-transport failures — unlike HostBuild, it does not hoist a reply-carried error
// — so a verb:tunnel exec failure with a healthy RPC was previously swallowed silently here).
func podTunnelOp(ctx context.Context, exec *sdk.Executor, method string, cfg *spec.TunnelConfig) error {
	body, err := json.Marshal(map[string]any{"plugin_input": map[string]any{"method": method, "config": cfg}})
	if err != nil {
		return err
	}
	resJSON, err := exec.InvokeProvider(ctx, "verb", "tunnel", sdk.OpRun, body, nil, sdk.InvokeProviderOpts{})
	if err != nil {
		return err
	}
	return tunnelReplyError(resJSON)
}

// tunnelReplyError decodes verb:tunnel's {error,name,config_path} reply and surfaces a non-empty
// Error field as a Go error (nil-safe on an empty/undecodable payload — best-effort, matching the
// caller's own best-effort warning framing). Shared by podTunnelOp (start/stop) so the fix applies
// uniformly rather than being re-derived ad hoc at a second call site.
func tunnelReplyError(resJSON []byte) error {
	if len(resJSON) == 0 {
		return nil
	}
	var rep struct {
		Error string `json:"error,omitempty"`
	}
	if json.Unmarshal(resJSON, &rep) == nil && rep.Error != "" {
		return errors.New(rep.Error)
	}
	return nil
}

// shellJoin renders an argv into a single shell-safe command string (each token shellquote.ShellQuote'd)
// for the served host executor, which runs a script string rather than an argv (the direct-mode
// detached-launch path — buildStartArgs produced the engine-resolved argv host-side).
func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = shellquote.ShellQuote(a)
	}
	return strings.Join(quoted, " ")
}

// podPrepareVenue builds the overlay image via HostBuild("overlay") (the host prep+resolve,
// which returns the render envelope) + renders the overlay Containerfile IN THE CANDY (P11c —
// the pod-only render body dissolved out of core) + runs podman build + the deploy-name alias tag
// via the served host executor. Returns a host-local shell venue (the plugin walks nothing — pod
// bakes into the image). The no-overlay path (no add_candy plans) tags the base as the deploy-name
// alias so deployment-name-keyed commands resolve it when deploy-name != image-name.
func podPrepareVenue(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	var opts spec.LifecycleOpts
	if len(p.Opts) > 0 {
		if err := json.Unmarshal(p.Opts, &opts); err != nil {
			return nil, fmt.Errorf("plugin-deploy-pod prepare-venue: decode opts: %w", err)
		}
	}
	// The base box name. Resolve it BEFORE the overlay build: the host's `overlay` builder takes
	// req.Image as the base ref (falling back to req.DeployName), so a raw deploy KEY reaching it
	// fails inside podman with `short-name "charly/check-sidecar-pod" did not resolve to an alias`.
	// An explicit image wins untouched; otherwise the deploy KEY is resolved through the plugin's
	// own deploy-key→box resolver, because a key is not a box name (a qualified bed is dispatched
	// as `ns/name` while its box is the declared `image:`). The SAME resolved name is the key into
	// the render-prepped envelope's Boxes (fetched below via the build:generate resolve call).
	baseName := resolveBaseBoxName(ctx, exec, p.Name, p.Image, "pod prepare-venue")
	reqJSON, err := json.Marshal(spec.OverlayBuildRequest{
		Dir: p.Dir, DeployName: p.Name, Image: baseName, Version: p.Version,
		DryRun: opts.DryRun, AssumeYes: opts.AssumeYes, AllowRepoChanges: opts.AllowRepoChanges,
		AllowRootTasks: opts.AllowRootTasks, WithServices: opts.WithServices,
	})
	if err != nil {
		return nil, err
	}
	resJSON, err := exec.HostBuild(ctx, "overlay", reqJSON)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod prepare-venue: overlay build: %w", err)
	}
	var reply spec.OverlayBuildReply
	if err := json.Unmarshal(resJSON, &reply); err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod prepare-venue: decode overlay reply: %w", err)
	}
	if reply.Error != "" {
		return nil, fmt.Errorf("plugin-deploy-pod prepare-venue: %s", reply.Error)
	}

	// Base-image metadata (User/Security/Registry) — read PLUGIN-SIDE (K3-W2): the host prep only
	// resolves+returns reply.BaseImage (the ref); this candy already imports deploykit, so it reads
	// the ai.opencharly.* labels itself via the SAME spec/container mechanism the host used to run
	// (deploykit.ExtractMetadata re-exports container.ExtractMetadata) — no host round-trip. Both the
	// no-overlay tag-only path and the overlay build path below need these (renderOverlaySecurityLabel/
	// tagDeployAlias), so extract once here.
	var baseUser string
	var baseSecurity *spec.Security
	var baseRegistry string
	if reply.BaseImage != "" {
		if rt, rterr := kit.ResolveRuntime(); rterr == nil {
			sel, selErr := resolvePodSelectionFor(ctx, exec, baseName, "", rt)
			if selErr == nil {
				if baseMeta, merr := deploykit.ExtractMetadata(string(sel.Engine), reply.BaseImage); merr == nil && baseMeta != nil {
					baseUser = baseMeta.User
					sec := baseMeta.Security
					baseSecurity = &sec
					baseRegistry = baseMeta.Registry
				}
			}
		}
	}

	// No overlay (no add_candy plans) → the base image is deploy-ready. Tag the deploy-name alias
	// so `charly config/start <deploy-name>` resolves the base image when deploy-name != image-name
	// (mirrors the former in-core pod-overlay Emit no-overlay branch). The host prep prepped the base
	// ref; the candy tags the alias via the served executor.
	resolvedImage := reply.BaseImage
	if len(reply.Plans) == 0 {
		if !opts.DryRun && reply.DeployName != "" && reply.BaseImage != "" {
			if err := tagDeployAlias(ctx, exec, reply, reply.BaseImage, opts, baseRegistry); err != nil {
				return nil, err
			}
		}
	} else {
		// Overlay path: fetch the render-prepped resolved-project envelope OURSELVES (#55 step3
		// 3-II) — via the SAME plugin-side resolveBuildEngine pipeline candy/plugin-build's own
		// build:box/build:generate drive runs, reached as a peer through
		// InvokeProvider("build","generate",OpResolve,…) rather than the host's (now-deleted)
		// NewGenerator reconstruction. This is the ONLY caller of the "generate"+OpResolve branch
		// outside plugin-build's own drive — it needs the SAME render-prep caches
		// (InitSystem/InitDef/BakedMetadata) build:project's deliberately-lean resolve never
		// populates (RDD-proven live, see build_overlay.go's header). Scope it to just the base box
		// + the overlay's add_candy refs (ExtraCandyRefs), threading Dir so the plugin resolves the
		// SAME project.
		plans := make([]*spec.InstallPlan, 0, len(reply.Plans))
		for _, v := range reply.Plans {
			plan, perr := deploykit.PlanFromView(v)
			if perr != nil {
				return nil, fmt.Errorf("plugin-deploy-pod prepare-venue: decode plan: %w", perr)
			}
			plans = append(plans, plan)
		}
		breq := generateResolveRequest(plans, baseName, p.Dir)
		breqJSON, merr := json.Marshal(breq)
		if merr != nil {
			return nil, fmt.Errorf("plugin-deploy-pod prepare-venue: marshal build-generate-resolve request: %w", merr)
		}
		resolveJSON, ierr := exec.InvokeProvider(ctx, "build", "generate", sdk.OpResolve, breqJSON, nil, sdk.InvokeProviderOpts{})
		if ierr != nil {
			return nil, fmt.Errorf("plugin-deploy-pod prepare-venue: build-generate-resolve: %w", ierr)
		}
		var resolveReply spec.BuildResolveReply
		if uerr := json.Unmarshal(resolveJSON, &resolveReply); uerr != nil {
			return nil, fmt.Errorf("plugin-deploy-pod prepare-venue: decode build-generate-resolve reply: %w", uerr)
		}
		if resolveReply.Error != "" {
			return nil, fmt.Errorf("plugin-deploy-pod prepare-venue: build-generate-resolve: %s", resolveReply.Error)
		}

		// Overlay path: render the overlay Containerfile in the candy + podman build + tag.
		overlayRef, berr := buildOverlay(ctx, exec, reply, resolveReply.ResolvedProject, plans, p.Dir, baseName, opts, baseUser, baseSecurity, baseRegistry)
		if berr != nil {
			return nil, berr
		}
		built, ierr2 := overlayImageBuilt(overlayRef)
		if ierr2 != nil {
			return nil, ierr2
		}
		resolvedImage = built
	}

	r := spec.PrepareVenueReply{Venue: spec.VenueDescriptor{Kind: "shell"}}
	if !opts.DryRun {
		r.Notes = []string{
			"Overlay image ready: " + resolvedImage,
			"To start the container, run: charly start " + reply.DeployName,
		}
		r.State = prepareVenueState(resolvedImage, reply.BaseImage, baseName, p.Node)
	}
	return marshalReply(r)
}

// overlayImageBuilt records that an overlay build created an image: the persistent image-list cache
// is invalidated so the next status run re-fetches the list, and a cache that cannot be cleared is
// the deploy's error. NAMED so the behaviour has a call site a test can drive.
func overlayImageBuilt(ref string) (string, error) {
	if err := kit.InvalidateImageCache(); err != nil {
		return "", err
	}
	return ref, nil
}

// prepareVenueState encodes the deploy-state delta a PrepareVenue reply carries back for the host
// to persist:
//
//   - the concrete add_candy overlay ref, ONLY when an overlay was actually built
//     (resolvedImage differs from the base);
//   - the deploy node's authored `engine:` selector, whenever the node selected one; when it
//     is present, the deploy's box/image name and the `pod` target ride along so a newly
//     created entry is a complete image-backed pod entry.
//
// Returns nil when there is neither an overlay nor a selector. The engine write is deliberately
// NOT gated on the overlay: a plain `pod:` deploy with `engine: containerd` must still remember
// its engine (opencharly/charly#1109). Carrying box + target alongside it is what keeps the
// entry valid when an older sdk/plugin-fleet (which does not yet know `engine`) decodes this
// patch: the entry is still a complete pod entry, and only the new field is dropped until those
// consumers adopt it.
//
// It marshals the TYPED spec.SaveDeployStateInput. That is the whole point of the helper, and it
// is not stylistic: the host decodes this blob into that struct, whose wire key is the
// CUE-generated `resolved_image`. The previous hand-built `map[string]any{"ResolvedImage": …}`
// therefore decoded to an EMPTY input — encoding/json's case-insensitive field match does not
// bridge the underscore — so `applyDeployState` saw nothing to write and returned false, and the
// overlay ref was NEVER persisted. Nothing failed loudly: the reply's Notes still printed "Overlay
// image ready", the write path still took its lock (leaving a charly.yml.lock next to a charly.yml
// that was never created), and the next `charly config` then resolved the deploy to the BASE image
// and rendered a quadlet running it — every add_candy overlay pod deploy silently ran the wrong
// image. Marshal the wire struct, never a key map. The `engine` field rides the same contract and
// would be dropped by the same mistake.
func prepareVenueState(resolvedImage, baseImage, box string, node *spec.Deploy) json.RawMessage {
	var in spec.SaveDeployStateInput
	if resolvedImage != "" && resolvedImage != baseImage {
		in.ResolvedImage = resolvedImage
	}
	if node != nil {
		in.Engine = node.Engine
	}
	if in.ResolvedImage == "" && in.Engine == "" {
		// Preserve the pre-existing no-overlay, no-selector contract: nothing to persist.
		return nil
	}
	// EVERY emitted patch carries the image and the target — not only the engine path.
	// The node-form writer derives the `pod:` discriminator from Target or an image/workload
	// indicator, and the LOADER requires `image:` on a pod entry
	// (spec/deploy_tree_validate.go, ValidateDeployRequiresBox). An overlay-only patch written
	// without `box` therefore produced an entry that classified as `pod` (it carries
	// `resolved_image`) but could not load — and a degraded load then makes sdk's
	// SaveDeployConfig refuse EVERY later write to the file ("holds N deploy entries but only M
	// load"), which locks the operator out of `charly config` until the file is hand-edited
	// (opencharly/plugin-deploy-pod#84).
	// An engine selector can arrive with NO overlay, so this path needs the image for the same
	// reason; without it the writer would emit a targetless `group:` entry and the next load
	// would reject `engine` there (spec/deploy_nodeform.go deployDiscForEntity). An older
	// sdk/plugin-fleet drops only the `engine` key and still writes a valid entry.
	// applyDeployState seeds Image/Target only when the entry has none, so an existing operator
	// value is never rewritten.
	in.Box = box
	in.Target = "pod"
	state, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	return state
}

// podStatus parses `charly status --json` for this deploy's row (the SAME best-effort scan the
// compiled-in pod lifecycle used).
func podStatus(ctx context.Context, exec *sdk.Executor, name string) (*pb.InvokeReply, error) {
	r, err := podCli(ctx, exec, true, true, "status", "--json")
	if err != nil {
		return marshalReply(map[string]any{"State": "unknown"})
	}
	state := "stopped"
	for _, line := range strings.Split(r.Stdout, "\n") {
		if !strings.Contains(line, name) {
			continue
		}
		switch {
		case strings.Contains(line, "running"):
			state = "running"
		case strings.Contains(line, "paused"):
			state = "paused"
		case strings.Contains(line, "crashed"):
			state = "crashed"
		}
		break
	}
	return marshalReply(map[string]any{"State": state, "Healthy": state == "running", "Details": map[string]string{"deploy": name}})
}

// podAttach runs the F12 interactive/live-stdio session (`charly shell` / `charly cmd`): the host
// resolved the venue command into p.Plan (#PodLiveStdioPlan); the plugin runs it over the served host
// executor via exec.RunInteractive, which inherits the operator's terminal (stdio never crosses the
// wire — only the script + the exit code). The exit round-trips as spec.PodExecReply.ExitCode so the
// host propagates it via *sdk.ExitCodeError. Distinct from podExec (OpShell, the #57 `charly service`
// capture leg). A spawn/signal failure (not a non-zero exit) is a real error.
func podAttach(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	var opts spec.PodAttachOpts
	if err := json.Unmarshal(p.Plan, &opts); err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod attach: decode opts: %w", err)
	}
	box, instance := spec.ParseDeployKey(p.Name)
	plan, err := resolvePodAttachPlan(ctx, exec, box, instance, opts)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod attach: resolve plan: %w", err)
	}
	exit, err := exec.RunInteractive(ctx, plan.Script)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod attach: %w", err)
	}
	return marshalReply(spec.PodExecReply{ExitCode: exit})
}

// podLogs streams/tails the container journal (F12): the host resolved the `<engine> logs`/`journalctl`
// stream command into p.Plan (#PodLiveStdioPlan); the plugin streams it LIVE to the operator via
// exec.RunStream (inherited stdout/stderr, host-held). This REPLACES the former podCli("logs") `charly
// logs` reentry — once `charly logs` routes through here (LifecycleTarget.Logs), that reentry would be
// an infinite loop.
func podLogs(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	var opts spec.PodLogsOpts
	if err := json.Unmarshal(p.Opts, &opts); err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod logs: decode opts: %w", err)
	}
	box, instance := spec.ParseDeployKey(p.Name)
	plan, err := resolvePodLogsPlan(ctx, exec, box, instance, opts)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod logs: resolve plan: %w", err)
	}
	exit, err := exec.RunStream(ctx, plan.Script)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-pod logs: %w", err)
	}
	return marshalReply(spec.PodExecReply{ExitCode: exit})
}

// podRebuild follows the pod rebuild sequence (image rebuild → check → deploy add → stop → config →
// start) — the path `charly update <pod-bed>` routes through (the disposable bed's fresh-rebuild R10
// gate). Each leg is a `charly` subcommand via the cli host-builder.
func podRebuild(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	// Decode the CANONICAL wire shape. The hand-rolled struct this replaced declared
	// `RebuildImage`/`DryRun`/`Tag` with no json tags while the host marshals
	// spec.DeployTargetRebuildOpts as `rebuild_image`/`dry_run`/`tag`, so `--build` decoded to
	// FALSE and the build leg never ran — silently, because every other leg succeeded and the
	// command exited 0 (opencharly/charly#1297). `tag` matched case-insensitively, which is why
	// `--tag` kept working and hid the mismatch.
	var ropts spec.DeployTargetRebuildOpts
	if len(p.Opts) > 0 {
		if err := json.Unmarshal(p.Opts, &ropts); err != nil {
			return nil, fmt.Errorf("plugin-deploy-pod rebuild: decode opts: %w", err)
		}
	}
	if ropts.DryRun {
		return marshalReply(struct{}{}) // dry-run: the host proxy prints nothing for Rebuild
	}
	if ropts.RebuildImage {
		// The box — confirmed to exist, or a refusal that says what was NOT rebuilt. A name the
		// project does not declare used to reach `box build` and no-op while the restart below
		// still ran (rebuild_box.go).
		baseRef, err := resolveRebuildBoxName(ctx, exec, p.Name, "pod rebuild")
		if err != nil {
			return nil, err
		}
		if _, err := podCli(ctx, exec, false, false, "box", "build", baseRef); err != nil {
			return nil, err
		}
		if r, err := podCli(ctx, exec, false, false, "check", "box", baseRef); err != nil {
			// exit 3 is the DELIBERATE skip (`no plan steps resolved for this image` —
			// opencharly/plugin-check#110): a non-result, not a failure. Treating it as fatal
			// made `update --build` impossible for any project whose boxes carry no plan steps,
			// AFTER the build had already succeeded (opencharly/charly#1327).
			if r.ExitCode != checkSkipExit {
				return nil, err
			}
		}
	}
	// A pinned --tag (the `charly update <name> --tag <tag>` flag) must reach the
	// re-deploy's `deploy add` AND the `config` leg, or the no-tag resolution re-selects
	// "newest local CalVer" — which, for a bed-run image tagged <bed>-<calver> (not a
	// plain CalVer), falls to the lexical tiebreak and can pick a STALE cached image.
	// The check-run's fresh-rebuild gate pins the per-run tag so it verifies the
	// JUST-BUILT image, not an older one.
	//
	// The `config` leg is where the quadlet's Image line is rendered. `deploy add` alone
	// is not enough: for a no-overlay deploy (no add_candy plans) prepareVenueState
	// returns nil (resolvedImage == baseImage), so the resolved ref is NOT persisted to
	// the per-host overlay, and a tag-less `config` re-resolves the base name to the
	// newest local CalVer — the same stale-image trap. Both legs must pin the same tag.
	// `deploy add` is the PROJECT route: with no `<ref>` it resolves the deploy from the
	// project's charly.yml and persists the per-host overlay. A deploy that exists ONLY in the
	// HOST config — created by `charly config <image>` or `deploy add <name> <ref>` — has no
	// project entry, so that leg fails with `no <ref> and charly.yml has no entry for "<name>"`
	// even though `charly deploy show <name>` resolves it, and `charly update` therefore cannot
	// be used on it at all (opencharly/charly#1249). Rebuilding an EXISTING deploy does not need
	// the project route: the `config` leg below re-renders the quadlet from the host entry, which
	// is exactly what re-resolves the image. So run `deploy add` only when the host has no entry
	// for this key — the fresh-deploy case the leg exists for.
	if !podRebuildHasHostEntry(ctx, exec, p.Name) {
		addArgs := []string{"deploy", "add", p.Name}
		if ropts.Tag != "" {
			addArgs = append(addArgs, "--tag", ropts.Tag)
		}
		if _, err := podCli(ctx, exec, false, false, addArgs...); err != nil {
			return nil, err
		}
	}
	_, _ = podCli(ctx, exec, false, true, "stop", p.Name) // best-effort (preserve config)
	configArgs := []string{"config", p.Name}
	if ropts.Tag != "" {
		configArgs = append(configArgs, "--tag", ropts.Tag)
	}
	if _, err := podCli(ctx, exec, false, false, configArgs...); err != nil {
		return nil, err
	}
	if _, err := podCli(ctx, exec, false, false, "start", p.Name); err != nil {
		return nil, err
	}
	return marshalReply(struct{}{})
}

// podRebuildHasHostEntry reports whether the HOST config already records this deploy key — the
// condition that makes the `deploy add` leg both unnecessary and impossible (opencharly/charly#1249):
// a host-config deploy has no project entry, and `config` alone re-renders it correctly.
//
// A config that cannot be READ is not a "no entry" answer: the caller keeps the project route in
// that case, so a broken reverse channel surfaces as the add leg's own error rather than silently
// skipping a fresh deploy's registration.
func podRebuildHasHostEntry(ctx context.Context, exec *sdk.Executor, name string) bool {
	dc, err := loadDeploy(ctx, exec, "pod rebuild host-entry check")
	if err != nil || dc == nil {
		return false
	}
	_, ok := dc.LookupKey(name)
	return ok
}

// podPostTeardown = `charly remove` (the container teardown, via the cli seam) + drop the synthesized
// <name>-overlay images itself via kit.RemoveImagesByReference (keep-image-gated; the host ships the
// resolved engine binary in EngineBin). pod ships no charly.yml RemoveEntries (host `charly remove`
// already cleaned the entry).
func podPostTeardown(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	if _, err := podCli(ctx, exec, false, false, "remove", p.Name); err != nil {
		return nil, err
	}
	// The holder unit config wrote beside the units `charly remove` deletes.
	box, instance := spec.ParseDeployKey(p.Name)
	if err := dropLeaseUnit(kit.ContainerNameInstance(box, instance)); err != nil {
		return nil, err
	}
	if !p.KeepImage {
		kit.RemoveImagesByReference(p.EngineBin, p.Name+"-overlay") // best-effort overlay-image drop
	}
	return marshalReply(spec.PostTeardownReply{})
}

// marshalReply marshals v into a *pb.InvokeReply.ResultJson.
func marshalReply(v any) (*pb.InvokeReply, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &pb.InvokeReply{ResultJson: b}, nil
}

// generateResolveRequest is prepare-venue's build:generate resolve request: the base box, the
// overlay's add_candy refs scoped to that box (deploykit.PlanAddCandyRefs, the ONE constructor; an
// unscoped ref collapses every deploy into one arbiter scope, #739), and the project dir.
func generateResolveRequest(plans []*spec.InstallPlan, baseName, dir string) spec.BuildRequest {
	return spec.BuildRequest{Boxes: []string{baseName}, ExtraCandyRefs: deploykit.PlanAddCandyRefs(plans, baseName), Dir: dir}
}
