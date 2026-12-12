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
	"github.com/opencharly/sdk/loaderkit"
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

// mountSeed is one fill of a volume: the box's content at Target into the storage at Source.
type mountSeed struct {
	Target string
	Source string
}

// seedBoxPath is the sdk's one copy of a box's content into a host directory; a package variable
// so a test can record the call.
var seedBoxPath = deploykit.SeedBoxPath

// fill starts an empty volume as the box's own content at the mount's guest path (D-VOL-7): once,
// because a directory that holds anything is not empty, and the box's content never lands beside
// what an operator or an earlier run put there.
func (b *boxSeed) fill(s mountSeed) error {
	entries, err := os.ReadDir(s.Source)
	if err != nil {
		return fmt.Errorf("reading %s: %w", s.Source, err)
	}
	if len(entries) > 0 {
		return nil
	}
	if err := seedBoxPath(b.Engine, b.ImageRef, b.Meta, s.Target, s.Source); err != nil {
		return fmt.Errorf("starting the volume at %s as the box's content at %s: %w", s.Source, s.Target, err)
	}
	return nil
}

// seedEncrypted fills the encrypted-backed mounts whose plaintext directory is mounted: the
// caller runs the encrypted-volume plan first.
func (d *deployMounts) seedEncrypted(b *boxSeed) error {
	if d == nil || b == nil {
		return nil
	}
	for _, s := range d.encryptedSeeds {
		if err := b.fill(s); err != nil {
			return err
		}
	}
	return nil
}

// deployMounts is a deployment's `mount:` map resolved: the rendered engine mount values, the
// writer leases it holds, and the fills it awaits before the container starts.
type deployMounts struct {
	args   []string
	leases []*deploykit.VolumeWriterLease
	pulls  []*deploykit.VolumePullRun
	// encryptedDirs are the plaintext directories of the encrypted-backed mounts, whose cipher
	// the unit mounts before start.
	encryptedDirs []string
	// ownedSources are every storage the realized volumes of the map can have (the engine volume,
	// the data directory, the encrypted plaintext), whichever backing the entry names.
	ownedSources []string
	// encryptedSeeds are the encrypted-backed mounts whose box content is filled after the
	// encrypted-volume plan has mounted their plaintext directory.
	encryptedSeeds []mountSeed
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

		// D-VOL-7: a writable volume with no other source starts as the box's content at the
		// mount's guest path. The engine fills a new named volume itself; a bind source is filled
		// here, an encrypted one once its plaintext is mounted. The box content comes first: a
		// `pull:` row fills what is still missing.
		if rc.Seed != nil && writable {
			switch backing {
			case deploykit.VolumeBackingBind:
				if e := rc.Seed.fill(mountSeed{Target: target, Source: source}); e != nil {
					return nil, fmt.Errorf("mount %q: %w", key, e)
				}
			case deploykit.VolumeBackingEncrypted:
				out.encryptedSeeds = append(out.encryptedSeeds, mountSeed{Target: target, Source: source})
			}
		}

		if len(mp.Pull) > 0 {
			run, e := runMountPull(ctx, rc, key, realName, backing, source, target, mp.Pull)
			if e != nil {
				return nil, e
			}
			if run != nil {
				out.pulls = append(out.pulls, run)
			}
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

// runMountPull fills a mount's volume from its `pull:` rows (D-PULL-1). The fill writes host-side,
// so it runs for a bind backing, whose content is the host directory itself. A named engine volume
// has no host root exposed by the SDK, and an encrypted volume's plaintext mount is established
// after config, so a `pull:` on either is refused — never a silent no-op.
func runMountPull(ctx context.Context, rc mountResolveContext, key, realName, backing, source, target string, rows []spec.Pull) (*deploykit.VolumePullRun, error) {
	if backing != deploykit.VolumeBackingBind {
		return nil, fmt.Errorf("mount %q: a pull: on a %q-backed volume cannot be filled host-side (%s); a bind-backed mount fills", key, backing, pullGap(backing))
	}
	env := rc.PullEnv
	env.VolumeRoot = source
	env.MountPath = target
	if env.LockRoot == "" {
		env.LockRoot = rc.StateDir
	}
	return deploykit.RunVolumePull(ctx, deploykit.VolumePullRequest{
		VolumeName: realName,
		Entries:    rows,
		Env:        env,
	})
}

// pullGap names why a non-bind backing's pull cannot run, so the operator reads the reason, not a
// generic refusal.
func pullGap(backing string) string {
	if backing == deploykit.VolumeBackingEncrypted {
		return "the encrypted plaintext mount is established after config, so the fill has no root"
	}
	return "a named engine volume's host root is not exposed by the SDK"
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
	mountPoints := map[string]spec.MountPoint{}
	if uf != nil {
		if mountPoints, err = boxMountPoints(uf, deployBoxBase(uf, dc, box, instance)); err != nil {
			return nil, err
		}
	}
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
		PullEnv: deploykit.PullEnv{
			// A `pull:` row's `command` arm (and its `unless:` guard) runs on the host, under the
			// row's own timeout; url rows use the SDK's FetchURL and source rows its
			// LocalSourceResolver defaults, so all three D-PULL-1 arms are reachable.
			RunCommand: runPullCommand,
			Logf:       func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
		},
	})
}

// loadProjectMounts resolves the deploy's PROJECT-authored `mount:` map — the D-VOL-2 form as
// written in the project's own charly.yml — over the merged-tree loader path (its own read: the
// unified file the caller holds is a different load). Returns nil when the project declares no
// mount map for this deploy (or there is no project). It is a package var so a unit test can stub it.
var loadProjectMounts = func(ctx context.Context, ex *sdk.Executor, box, instance string) (map[string]spec.Mount, error) {
	dir, err := projectDirFor(ctx, ex, box)
	if err != nil {
		return nil, fmt.Errorf("resolve the project dir for %q: %w", box, err)
	}
	if dir == "" {
		return nil, nil
	}
	tree, err := loaderkit.ResolveMergedTreeViaExecutor(ctx, ex, dir)
	if err != nil {
		return nil, err
	}
	return projectMountsFromTree(tree, spec.DeployKey(box, instance)), nil
}

// projectMountsFromTree is the pure part of loadProjectMounts: the merged tree's entry for one
// deploy key carries the deployment's authored `mount:` map (the reflection merge copies the
// non-zero Mount field from the project node). A missing key or an empty map is nil.
func projectMountsFromTree(tree map[string]spec.DeployNode, key string) map[string]spec.Mount {
	node, ok := tree[key]
	if !ok || len(node.Mount) == 0 {
		return nil
	}
	return node.Mount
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

// boxMountPoints is the box chain's declared mount points (D-VOL-1) by name, the outermost box
// winning. loaderkit.CandyMountsForBox reads them: a candy the project discovers or imports is a
// `from:` directory reference in uf.Candy, whose manifest it opens.
func boxMountPoints(uf *spec.UnifiedFile, base string) (map[string]spec.MountPoint, error) {
	declared, err := loaderkit.CandyMountsForBox(uf, base)
	if err != nil {
		return nil, fmt.Errorf("the mount points of box %q: %w", base, err)
	}
	out := make(map[string]spec.MountPoint, len(declared))
	for _, m := range declared {
		out[m.Name] = spec.MountPoint{Path: spec.GuestPath(m.Path), Lease: m.Lease, Writable: m.Writable, Pull: m.Pull}
	}
	return out, nil
}
