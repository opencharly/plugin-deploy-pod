package deploypod

// mount_resolve.go — the pod substrate's consumer of the D-VOL mount surface. A deployment's
// `mount:` map (D-VOL-2) names, per key, a volume: a top-level `volume` node by `name`,
// or an implicit inner node configured by `type`/`host`. This file resolves it the way DESIGN says
// and hands the result to the SAME emission seam the volume flags use:
//
//   - the realized name is the node's D-NEST-4 foreign name and ONE mapping turns it into
//     storage for every backing — engine volume, data dir, encrypted plaintext (D-VOL-3,
//     deploykit.VolumeStorageFor);
//   - a writable mount takes a lease in the volume's lease mode before the container starts;
//     an exclusive conflict surfaces the SDK's named refusal (D-VOL-6,
//     deploykit.AcquireVolumeWriterLease);
//   - a mount is rendered with its SELinux label and the read-only the backing enforces —
//     never only declared (D-VOL-6, deploykit.RenderMount);
//   - a `pull:` fills the volume no-clobber, background rows awaited before start (D-PULL-1,
//     deploykit.RunVolumePull; D-VOL-4).
//
// The rendered values (`source:target[:opts]`) are the body of a podman `-v` / quadlet `Volume=`,
// so they ride the ONE existing extra-mount channel (`spec.SecurityConfig.Mounts`), which both the
// engine `start_plan` argv (engine_ops.go) and `GenerateQuadlet` already render. One insertion thus
// covers direct, quadlet and systemd-unit. The deployment's volumes are this `mount:` map, with the
// command-line placements (the `--volume`/`--bind`/`--encrypt` flags and CHARLY_VOLUMES_<BOX>,
// mount_flags.go) layered over it per key and the per-host document's own `mount:` entries merged
// into it by the loader; the project-authored `volume:` map is refused at load, and the per-host
// record's `volume:` list places the label volumes the map does not render.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/sdk/rawbody"
	"github.com/opencharly/spec/spec"
	"github.com/opencharly/spec/storeroot"
)

// boxSeed names the box whose content fills a mount's empty volume: the engine that runs the
// one-shot copy, the image, and its metadata (the pod user's mapping).
type boxSeed struct {
	Engine   string
	ImageRef string
	Meta     *spec.BoxMetadata
}

// fillEncrypted fills the encrypted-backed mounts, whose plaintext directory is mounted: the
// caller runs the encrypted-volume plan first. Each `from:` fill comes before the `pull:` rows,
// and every background row completes here, while the plaintext is still mounted.
func (d *deployMounts) fillEncrypted(ctx context.Context) error {
	if d == nil {
		return nil
	}
	for _, f := range d.encryptedSeeds {
		if err := fillVolume(f); err != nil {
			return err
		}
	}
	for _, p := range d.encryptedPulls {
		run, err := deploykit.RunVolumePull(ctx, p.req)
		if err := errors.Join(err, run.Wait(ctx)); err != nil {
			return fmt.Errorf("mount %q: %w", p.key, err)
		}
	}
	return nil
}

// encryptedPull is the `pull:` of one encrypted-backed mount.
type encryptedPull struct {
	key string
	req deploykit.VolumePullRequest
}

// deployMounts is a deployment's `mount:` map resolved: the rendered engine mount values, the
// writer leases it holds, and the fills it awaits before the container starts.
type deployMounts struct {
	args   []string
	leases []*deploykit.VolumeWriterLease
	pulls  []*deploykit.VolumePullRun
	// leaseLocks are the lease files of the exclusive writable mounts, which the deployment's
	// holder keeps while its container runs (D-VOL-6).
	leaseLocks []string
	// encryptedDirs are the plaintext directories of the encrypted-backed mounts, whose cipher
	// the unit mounts before start.
	encryptedDirs []string
	// ownedSources are every storage the realized volumes of the map can have (the engine volume,
	// the data directory, the encrypted plaintext), whichever backing the entry names.
	ownedSources []string
	// encryptedSeeds are the encrypted-backed mounts whose box content is filled after the
	// encrypted-volume plan has mounted their plaintext directory.
	encryptedSeeds []deploykit.VolumeFill
	// encryptedPulls are the `pull:` rows of the encrypted-backed mounts, which run after the
	// seeds, into the mounted plaintext.
	encryptedPulls []encryptedPull
	// targets are the guest paths the map's mounts render at, expanded to absolute paths: the
	// guest paths no other surface may mount.
	targets []string
}

// release drops every held lease. A nil/empty deployMounts is safe.
func (d *deployMounts) release() {
	if d == nil {
		return
	}
	for _, l := range d.leases {
		_ = l.Release()
	}
	d.leases = nil
}

// waitPulls blocks until every background fill completed. It must run AFTER the fill starts and
// BEFORE the container starts, so the workload never sees a half-filled volume (D-PULL-1).
func (d *deployMounts) waitPulls(ctx context.Context) error {
	if d == nil {
		return nil
	}
	for _, p := range d.pulls {
		if err := p.Wait(ctx); err != nil {
			return err
		}
	}
	d.pulls = nil
	return nil
}

// withoutRendered returns the extra mounts without the ones this deployment's `mount:` map owns:
// a rendered value, a stored value naming the same guest path as one, and a stored value naming
// any storage of a volume the map realizes (D-VOL-3: the engine volume, the data directory or the
// encrypted plaintext of the realized name). The per-host record stores the authored and the
// label-declared mounts; the rendered ones are derived from the map at every emission, so a copy
// a record still holds never shadows a later edit of the guest path or the backing.
func withoutRendered(mounts []string, d *deployMounts) []string {
	if d == nil {
		return mounts
	}
	owned := map[string]bool{}
	for _, r := range d.args {
		_, dst, _ := strings.Cut(r, ":")
		dst, _, _ = strings.Cut(dst, ":")
		owned["dst\x00"+dst] = true
	}
	for _, src := range d.ownedSources {
		owned["src\x00"+src] = true
	}
	var kept []string
	for _, m := range mounts {
		src, dst, _ := strings.Cut(m, ":")
		dst, _, _ = strings.Cut(dst, ":")
		if slices.Contains(d.args, m) || owned["src\x00"+src] || owned["dst\x00"+dst] {
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

// withoutMountedPaths returns the image label's volumes without the ones whose guest path the
// deployment's `mount:` map renders: a path has one mount, and where the map names it the map is
// the surface. The label's own path may be spelled `~/`, so it is expanded with the box user's
// home before it is compared with the rendered (already expanded) targets.
func withoutMountedPaths(labelVolumes []spec.VolumeMount, d *deployMounts, home string) []spec.VolumeMount {
	if d == nil || len(d.targets) == 0 {
		return labelVolumes
	}
	var kept []spec.VolumeMount
	for _, lv := range labelVolumes {
		if slices.Contains(d.targets, deploykit.ExpandGuestPath(lv.ContainerPath, home)) {
			continue
		}
		kept = append(kept, lv)
	}
	return kept
}

// mountResolveContext is everything resolveDeployMounts needs. It is a struct so a unit test can
// point the roots at a temp dir and control the host SELinux fact, instead of driving the
// operator's real store.
type mountResolveContext struct {
	// DeploymentIdentity is the dotted deployment identity (deploykit.DeploymentVolumeIdentity).
	DeploymentIdentity string
	// Mounts is the deployment's authored `mount:` map.
	Mounts map[string]spec.Mount
	// MountPoints is the box chain's declared mount points by name (D-VOL-1); the lease mode,
	// the fill rows and (when the mount names no path) the guest path come from it.
	MountPoints map[string]spec.MountPoint
	// DataHome, RuntimeDir and StateDir are the D-STORE-1 roots storage, plaintext and
	// lease/lock live under.
	DataHome   string
	RuntimeDir string
	StateDir   string
	// Home is the home of the box's user (the image's ai.opencharly.home label, D-SCH-7's
	// `base_user`): a mount point's guest `~/` path is relative to it. Empty when the image
	// carries no home; a `~/` guest path then refuses rather than rendering relative.
	Home string
	// RenderOnly renders the mount values and the encrypted plaintext directories only: it takes
	// no writer lease, starts no fill and creates no directory. A unit regeneration needs the text
	// a unit carries, not the volume's content.
	RenderOnly bool
	// Seed is the box a writable mount's empty volume starts as (D-VOL-7): its content at the
	// mount's guest path. Nil fills nothing.
	Seed *boxSeed
	// SELinux is the host's SELinux state (deploykit.HostSELinuxEnabled in production).
	SELinux bool
	// PullEnv carries optional seams a fill needs beyond the local file system (a command arm's
	// venue runner). Its VolumeRoot/MountPath/LockRoot are set by the resolver.
	PullEnv deploykit.PullEnv
	// Volumes are the load's written top-level volume nodes, by name.
	Volumes map[string]spec.VolumeFields
	// Box is the deployment's box, which declares the mount points; a refusal names it (D-VAL-18).
	Box string
	// BoxImage resolves the box a volume node's `from:` names to its image.
	BoxImage func(box string) (string, *spec.BoxMetadata, error)
}

// resolveDeployMounts resolves a deployment's `mount:` map into rendered mount values, held
// writer leases and pending fills. Every lease taken before an error is released, so a failed
// resolve leaves no lease behind.
func resolveDeployMounts(ctx context.Context, rc mountResolveContext) (out *deployMounts, err error) {
	out = &deployMounts{}
	if len(rc.Mounts) == 0 {
		return out, nil
	}
	keys := make([]string, 0, len(rc.Mounts))
	for key := range rc.Mounts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	defer func() {
		if err != nil {
			out.release()
			out = nil
		}
	}()

	for _, key := range keys {
		mount := rc.Mounts[key]
		name, _ := mount.Name.(string)
		from := string(rc.Volumes[name].From)
		mount, mp, e := applyVolumeNode(mount, rc.MountPoints[key], rc.Volumes, rc.Box)
		if e != nil {
			return nil, fmt.Errorf("mount %q: %w", key, e)
		}

		realName, e := deploykit.RealizedVolumeName(rc.DeploymentIdentity, key, mount)
		if e != nil {
			return nil, fmt.Errorf("mount %q: %w", key, e)
		}
		storage, e := deploykit.VolumeStorageFor(realName, rc.DataHome, rc.RuntimeDir)
		if e != nil {
			return nil, fmt.Errorf("mount %q: %w", key, e)
		}

		out.ownedSources = append(out.ownedSources, storage.EngineVolume, storage.DataDir, storage.EncryptedPlainDir)
		backing := mount.Type
		if backing == "" {
			backing = deploykit.DefaultVolumeBacking
		}
		// An encrypted-backed mount renders its plaintext directory; the gocryptfs cipher is
		// mounted there by the encrypted-volume plan (enc_tunnel_resolve.go) before the
		// container starts, and by the unit's ExecStartPre at boot.
		target := string(mount.Path)
		if target == "" {
			target = string(mp.Path)
		}
		if target == "" {
			return nil, fmt.Errorf("mount %q: no guest path — set mount.path or declare a candy mount point at that key (D-VOL-2)", key)
		}
		// D-SCH-7: a guest path is absolute or `~/`, relative to the home of the box's user. The
		// one expander (deploykit.ExpandGuestPath) resolves the `~/` form and leaves every other
		// spelling (bare `~`, a variable — both schema-refused) as written; a relative path that
		// survives is refused, never rendered to the engine (podman rejects it anyway).
		target = deploykit.ExpandGuestPath(target, rc.Home)
		if !strings.HasPrefix(target, "/") {
			return nil, fmt.Errorf("mount %q: the guest path %q is not absolute after #GuestPath expansion (the `~/` form needs the box user's home, the image's ai.opencharly.home, and a variable is never a guest path); refusing to render it", key, target)
		}
		out.targets = append(out.targets, target)
		source, e := mountSource(mount, storage, backing)
		if e != nil {
			return nil, fmt.Errorf("mount %q: %w", key, e)
		}
		if backing == deploykit.VolumeBackingEncrypted {
			out.encryptedDirs = append(out.encryptedDirs, source)
		}
		if backing == deploykit.VolumeBackingBind && !rc.RenderOnly {
			// A bind source is a host directory the engine mounts; ensure it exists so a mount
			// with no fill still has its backing (podman would create it, but only after start).
			if e := os.MkdirAll(source, 0o755); e != nil {
				return nil, fmt.Errorf("mount %q: create bind source %s: %w", key, source, e)
			}
		}

		writable := deploykit.MountWritable(mount)
		leaseMode := effectiveLeaseMode(mp.Lease)
		rendered, e := deploykit.RenderMount(deploykit.MountRenderInput{
			Source:   source,
			Target:   target,
			Backing:  backing,
			Shared:   leaseMode == deploykit.VolumeLeaseShared,
			ReadOnly: !writable,
		}, deploykit.MountRenderOptions{SELinux: rc.SELinux})
		if e != nil {
			return nil, fmt.Errorf("mount %q: %w", key, e)
		}
		out.args = append(out.args, rendered.PodmanArg())
		if writable && leaseMode == deploykit.VolumeLeaseExclusive {
			out.leaseLocks = append(out.leaseLocks, deploykit.VolumeLeasePath(rc.StateDir, realName))
		}
		if rc.RenderOnly {
			continue
		}

		// The writer lease is taken BEFORE the container starts (D-VOL-6). A reader
		// (writable:false) and a shared-mode writer take a no-op lease that conflicts with no
		// one; an exclusive writer is refused with the SDK's VolumeLeaseConflictError naming both
		// deployments, surfaced verbatim so the operator sees who holds the volume.
		lease, e := deploykit.AcquireVolumeWriterLease(deploykit.VolumeLeaseRequest{
			LeaseRoot: rc.StateDir,
			Volume:    realName,
			Mode:      leaseMode,
			Writable:  writable,
			Holder:    rc.DeploymentIdentity,
		})
		if e != nil {
			return nil, fmt.Errorf("mount %q: %w", key, e)
		}
		if lease != nil {
			out.leases = append(out.leases, lease)
		}

		// D-VOL-7: a volume starts as its node's `from:`; without one, a writable volume starts as
		// the box's content at the mount's guest path. The engine copies that into an empty named
		// volume itself, so a named volume is filled here only when a `pull:` would write it
		// first. A bind source is filled here, an encrypted one once its plaintext is mounted. The
		// fill comes first: a `pull:` row fills what is still missing.
		var fill *deploykit.VolumeFill
		if from != "" {
			if fill, e = rc.fromFill(from, target); e != nil {
				return nil, fmt.Errorf("mount %q: %w", key, e)
			}
		} else if rc.Seed != nil && (backing == deploykit.VolumeBackingNamed && len(mp.Pull) > 0 || backing != deploykit.VolumeBackingNamed && writable) {
			fill = &deploykit.VolumeFill{Engine: rc.Seed.Engine, ImageRef: rc.Seed.ImageRef, Meta: rc.Seed.Meta, BoxPath: target}
		}
		if fill != nil {
			fill.Volume, fill.Dest, fill.LockRoot = realName, source, rc.StateDir
			if backing == deploykit.VolumeBackingEncrypted {
				out.encryptedSeeds = append(out.encryptedSeeds, *fill)
			} else if e := fillVolume(*fill); e != nil {
				return nil, fmt.Errorf("mount %q: %w", key, e)
			}
		}

		if len(mp.Pull) > 0 {
			req, e := rc.pullRequest(key, realName, backing, source, target, mp.Pull)
			if e != nil {
				return nil, e
			}
			if backing == deploykit.VolumeBackingEncrypted {
				out.encryptedPulls = append(out.encryptedPulls, encryptedPull{key: key, req: req})
				continue
			}
			run, e := deploykit.RunVolumePull(ctx, req)
			if e != nil {
				return nil, e
			}
			out.pulls = append(out.pulls, run)
		}
	}
	return out, nil
}

// mountSource is the mount's backing source: a bind mount's host path (its own `host` when one is
// authored, else the D-VOL-3 data dir), or the realized storage the backing selects.
func mountSource(mount spec.Mount, storage deploykit.VolumeStorage, backing string) (string, error) {
	if backing == deploykit.VolumeBackingBind && mount.Host != "" {
		return expandHostPath(string(mount.Host))
	}
	return storage.Path(backing)
}

// expandHostPath expands a #HostPath: a leading `~/`, and any `$…` token from the environment.
func expandHostPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("the host path is empty")
	}
	if p == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve the home dir for %q: %w", p, err)
		}
		return home, nil
	}
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve the home dir for %q: %w", p, err)
		}
		return filepath.Join(home, p[2:]), nil
	}
	return os.ExpandEnv(p), nil
}

// engineVolumePullEnv is the sdk's environment for a pull into an engine volume; a package
// variable so a test can stand a directory in for the volume.
var engineVolumePullEnv = deploykit.EngineVolumePullEnv

// pullRequest is the fill a mount's `pull:` rows ask for (D-PULL-1). It writes `source`, the
// volume's host directory: a bind mount's directory, or an encrypted volume's plaintext, which
// holds content only while it is mounted. A named engine volume is written through the box's
// containers instead; a `command` row runs on the host, which cannot write one, so it is refused
// there — never run to no effect.
func (rc mountResolveContext) pullRequest(key, realName, backing, source, target string, rows []spec.Pull) (deploykit.VolumePullRequest, error) {
	env := rc.PullEnv
	env.VolumeRoot = source
	env.MountPath = target
	if env.LockRoot == "" {
		env.LockRoot = rc.StateDir
	}
	if backing == deploykit.VolumeBackingNamed {
		if rc.Seed == nil {
			return deploykit.VolumePullRequest{}, fmt.Errorf("mount %q: pull: no box image to write the named volume with", key)
		}
		for _, row := range rows {
			_, arm, err := deploykit.DecodePull(row)
			if err != nil {
				return deploykit.VolumePullRequest{}, fmt.Errorf("mount %q: %w", key, err)
			}
			if arm == deploykit.PullCommand {
				return deploykit.VolumePullRequest{}, fmt.Errorf("mount %q: a command pull runs on the host, which cannot write a named engine volume; a url or source row fills it", key)
			}
		}
		env = engineVolumePullEnv(env, deploykit.EngineVolume{Engine: rc.Seed.Engine, ImageRef: rc.Seed.ImageRef, Meta: rc.Seed.Meta, Name: source})
	}
	return deploykit.VolumePullRequest{VolumeName: realName, Entries: rows, Env: env}, nil
}

// effectiveLeaseMode is the lease mode a writer takes: the mount point's declared `lease`, else the
// schema default deploykit.DefaultVolumeLease (`exclusive`). The mount point's `lease` is the
// candy's contract for the mount (D-VOL-1); a volume node may only tighten it (D-VOL-6).
func effectiveLeaseMode(lease string) string {
	switch lease {
	case deploykit.VolumeLeaseShared, deploykit.VolumeLeaseExclusive:
		return lease
	}
	return deploykit.DefaultVolumeLease
}

// resolveDeployMountsForConfig is the production entry: it reads the deployment's project-authored
// `mount:` map, the box chain's declared mount points (from the caller's already-loaded unified
// file, so no second project load), layers the command-line placements over that map per key
// (DESIGN §14.5), and reads the D-STORE-1 roots, then resolves.
func resolveDeployMountsForConfig(ctx context.Context, ex *sdk.Executor, dc *deploykit.DeployConfig, uf *spec.UnifiedFile, box, instance, home string, renderOnly bool, placements map[string]spec.Mount, seed *boxSeed) (*deployMounts, error) {
	mounts, err := loadProjectMounts(ctx, ex, box, instance)
	if err != nil {
		return nil, fmt.Errorf("resolving the project-declared mount map: %w", err)
	}
	mounts = layerMountPlacements(mounts, placements)
	if len(mounts) == 0 {
		return &deployMounts{}, nil
	}
	rp, base, err := deployBoxProject(ctx, ex, dc, uf, box, instance)
	if err != nil {
		return nil, err
	}
	mountPoints := boxMountPoints(rp, base)
	volumes, err := allVolumeNodes(ctx, ex, uf)
	if err != nil {
		return nil, err
	}
	dataHome, err := storeroot.DataDir()
	if err != nil {
		return nil, fmt.Errorf("resolve the data root: %w", err)
	}
	runtimeDir, err := storeroot.Dir(storeroot.RootRuntime)
	if err != nil {
		return nil, fmt.Errorf("resolve the runtime root: %w", err)
	}
	stateDir, err := storeroot.Dir(storeroot.RootState)
	if err != nil {
		return nil, fmt.Errorf("resolve the state root: %w", err)
	}
	return resolveDeployMounts(ctx, mountResolveContext{
		DeploymentIdentity: deploykit.DeploymentVolumeIdentity(box, instance),
		Box:                box,
		RenderOnly:         renderOnly,
		Seed:               seed,
		Mounts:             mounts,
		MountPoints:        mountPoints,
		Volumes:            volumes,
		Home:               home,
		DataHome:           dataHome,
		RuntimeDir:         runtimeDir,
		StateDir:           stateDir,
		SELinux:            deploykit.HostSELinuxEnabled(),
		BoxImage:           localBoxImage(seedEngine(seed)),
		PullEnv: deploykit.PullEnv{
			// A `pull:` row's `command` arm (and its `unless:` guard) runs on the host, under the
			// row's own timeout; url rows use the SDK's FetchURL and source rows its
			// LocalSourceResolver defaults, so all three D-PULL-1 arms are reachable.
			RunCommand: runPullCommand,
			Logf:       func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
		},
	})
}

// projectDirOf is the directory of the project a deploy belongs to, "" when there is none. It is a
// package var so a unit test can stand in for the host.
var projectDirOf = projectDirFor

// mergedProjectTree is the loader's merged deploy tree of a project. It is a package var so a
// unit test can supply a tree without a host.
var mergedProjectTree = loaderkit.ResolveMergedTreeViaExecutor

// loadProjectNode is the deploy's PROJECT node: its entry in the merged tree, read over the loader
// path (its own read: the unified file a caller holds is a different load), so the fields the linker
// resolved, an entry default included, are present. The second result is false when there is no
// project or it declares no such deploy.
func loadProjectNode(ctx context.Context, ex *sdk.Executor, box, instance string) (spec.DeployNode, bool, error) {
	dir, err := projectDirOf(ctx, ex, box)
	if err != nil {
		return spec.DeployNode{}, false, fmt.Errorf("resolve the project dir for %q: %w", box, err)
	}
	if dir == "" {
		return spec.DeployNode{}, false, nil
	}
	tree, err := mergedProjectTree(ctx, ex, dir)
	if err != nil {
		return spec.DeployNode{}, false, err
	}
	node, ok := tree[spec.DeployKey(box, instance)]
	return node, ok, nil
}

// loadProjectMounts resolves the deploy's PROJECT-authored `mount:` map — the D-VOL-2 form as
// written in the project's own charly.yml. Returns nil when the project declares no mount map for
// this deploy (or there is no project). It is a package var so a unit test can stub it.
var loadProjectMounts = func(ctx context.Context, ex *sdk.Executor, box, instance string) (map[string]spec.Mount, error) {
	node, ok, err := loadProjectNode(ctx, ex, box, instance)
	if err != nil || !ok || len(node.Mount) == 0 {
		return nil, err
	}
	return node.Mount, nil
}

// loadProjectPublish is the deploy's PROJECT-authored `publish:` map (D-PUB-1), or nil. It is a
// package var so a unit test can stub it.
var loadProjectPublish = readProjectPublish

// readProjectPublish reads a project node's `publish:` map.
func readProjectPublish(ctx context.Context, ex *sdk.Executor, box, instance string) (map[string]spec.Publication, error) {
	node, ok, err := loadProjectNode(ctx, ex, box, instance)
	if err != nil || !ok || len(node.Publish) == 0 {
		return nil, err
	}
	return node.Publish, nil
}

// runPullCommand runs a `pull:` row's command arm on the host: the row's shell, the row's named
// user when it carries one (the invoking user otherwise). The context carries the row's timeout.
func runPullCommand(ctx context.Context, command, runAs string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	if runAs != "" {
		u, err := user.Lookup(runAs)
		if err != nil {
			// The row named a user the host does not have: say so rather than silently running the
			// fill as the invoking user.
			return "", "", -1, fmt.Errorf("pull command: the row's run_as user %q is unknown on this host: %w", runAs, err)
		}
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}
	}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out.String(), errb.String(), ee.ExitCode(), nil
		}
		return out.String(), errb.String(), -1, err
	}
	return out.String(), errb.String(), 0, nil
}

// resolvedProjectFor is the host's resolved-project envelope for the project box belongs to, or nil
// when there is no project. It is the one view that carries every candy a box composes, a candy
// composed by a remote reference included (D-DEF-3: a plugin receives resolved values). It is a
// package var so a unit test can supply an envelope.
var resolvedProjectFor = func(ctx context.Context, ex *sdk.Executor, box string) (*spec.ResolvedProject, error) {
	dir, err := projectDirFor(ctx, ex, box)
	if err != nil {
		return nil, fmt.Errorf("resolve the project dir for %q: %w", box, err)
	}
	if dir == "" {
		return nil, nil
	}
	rp, err := resolvedProjectAt(ctx, ex, dir)
	if err != nil {
		return nil, fmt.Errorf("resolve the project of %q: %w", box, err)
	}
	return rp, nil
}

// resolvedProjectAt is the resolved-project envelope of the document in dir. It is a package var so
// a unit test can supply an envelope.
var resolvedProjectAt = func(ctx context.Context, ex *sdk.Executor, dir string) (*spec.ResolvedProject, error) {
	reqJSON, err := json.Marshal(spec.ResolvedProjectRequest{Dir: dir})
	if err != nil {
		return nil, err
	}
	resJSON, err := ex.InvokeProvider(ctx, "build", "project", sdk.OpResolve, reqJSON, nil, sdk.InvokeProviderOpts{})
	if err != nil {
		return nil, err
	}
	var rp spec.ResolvedProject
	if err := json.Unmarshal(resJSON, &rp); err != nil {
		return nil, fmt.Errorf("decode the resolved project: %w", err)
	}
	return &rp, nil
}

// deployBoxProject is the envelope that holds the box a deployment runs, with the box's name in it.
// A namespaced image (D-VAL-9) the project does not hold names a box of a repository the local
// document imports (D-DOC-3), so it is read from the local document's envelope. Without a project
// (uf is nil) and without such an image the envelope is nil, which declares no mount point.
func deployBoxProject(ctx context.Context, ex *sdk.Executor, dc *deploykit.DeployConfig, uf *spec.UnifiedFile, box, instance string) (*spec.ResolvedProject, string, error) {
	var rp *spec.ResolvedProject
	base := box
	if uf != nil {
		var err error
		if rp, err = resolvedProjectFor(ctx, ex, box); err != nil {
			return nil, "", err
		}
		base = deployBoxBase(uf, dc, box, instance)
	}
	image := deployImage(dc, box, instance)
	// A namespaced box name is dotted and, unlike a registry reference, has no slash.
	if !strings.Contains(image, ".") || strings.Contains(image, "/") {
		return rp, base, nil
	}
	if rp != nil {
		if _, ok := rp.Boxes[image]; ok {
			return rp, image, nil
		}
	}
	path, err := kit.DefaultDeployConfigPath(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("locate the local document: %w", err)
	}
	local, err := resolvedProjectAt(ctx, ex, filepath.Dir(path))
	if err != nil {
		return nil, "", fmt.Errorf("resolve the box %q the local document imports: %w", image, err)
	}
	if local != nil {
		if _, ok := local.Boxes[image]; ok {
			return local, image, nil
		}
	}
	return rp, base, nil
}

// boxMountPoints is the box chain's declared mount points (D-VOL-1) by name, read from the resolved
// envelope: the outermost box first, and within a box each composed candy before the candies it
// includes, the first declaration of a name winning. The walk ends at a box whose base is an
// external image. An unwritten lease takes #MountPoint's schema default.
func boxMountPoints(rp *spec.ResolvedProject, base string) map[string]spec.MountPoint {
	out := map[string]spec.MountPoint{}
	if rp == nil {
		return out
	}
	seen := map[string]bool{}
	var addCandy func(ref string)
	addCandy = func(ref string) {
		if seen[ref] {
			return
		}
		seen[ref] = true
		cv, ok := rp.Candies[ref]
		if !ok {
			return
		}
		for name, mp := range rawbody.DecodeMap[spec.ResolvedCandyMount](cv.Volumes, "mounts") {
			if _, declared := out[name]; declared {
				continue
			}
			lease := mp.Lease
			if lease == "" {
				lease = deploykit.DefaultVolumeLease
			}
			out[name] = spec.MountPoint{Path: spec.GuestPath(mp.Path), Lease: lease, Writable: mp.Writable, Pull: mp.Pull}
		}
		for _, included := range cv.IncludedCandy {
			addCandy(string(included))
		}
	}
	visited := map[string]bool{}
	for name := base; name != "" && !visited[name]; {
		visited[name] = true
		bv, ok := rp.Boxes[name]
		if !ok {
			break
		}
		for _, ref := range bv.Candy {
			addCandy(ref)
		}
		if bv.IsExternalBase {
			break // its base is an image, not a box: the chain ends here
		}
		name = bv.Base
		if name == "" {
			name = bv.From
		}
	}
	return out
}
