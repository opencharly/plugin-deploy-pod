// volume_root.go — the named-volume ROOT-ownership reconcile.
//
// A named volume's root directory ownership is fixed by the engine at the moment the volume is
// first populated, and never revisited. With podman, populating a VOLUME THAT IS STILL EMPTY mounts
// the image's directory over it (the documented copy-up), so the volume's root takes that
// directory's ownership — mapped through the container's userns. A volume that is already
// NON-EMPTY is passed through exactly as it is, root ownership included. So a volume first
// populated from an image revision whose directory was root-owned keeps a root-owned root for
// every later deploy of that (deploy, volume) pair, even after the image is corrected: the
// contents are correctly 1000-owned while the root is not, and a runtime user of uid 1000 cannot
// create its own files there.
//
// Measured on a disposable R10 bed: `charly check run check-githubrunner-pod` attached a volume
// populated weeks earlier from an image whose actions-runner directory was root-owned, and the
// runner's config.sh died with `Access to the path '/home/user/actions-runner/_diag' is denied`
// (exit 134), while the same image against a FRESH volume of the same path came out correct — which
// is why this cannot be fixed in the image alone, and why the deploy path must reconcile the root
// on every config rather than rely on the engine's one-shot creation. A deploy that re-runs is
// exactly the normal case: `charly remove` deliberately keeps named volumes (its `--purge` flag is
// spelled "Also remove named volumes"), so a bed is not hermetic after a failed or aborted run.
package deploypod

import (
	"context"
	"fmt"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
)

// volumeRootScratchPath is where the reconcile mounts the volume inside its throwaway container.
// It is deliberately NOT the volume's real container path: mounting an EMPTY named volume at a path
// that exists in the image triggers the engine's copy-up, so a repair that is meant to change
// nothing but the root's OWNERSHIP would populate the volume as a side effect. The scratch path
// exists in no image, so the mount stays empty and the mount point — the volume's root directory —
// is the only thing this helper touches.
const volumeRootScratchPath = "/charly-volume-root"

// Every emitter that can create the deploy's container — the engine `start_plan` argv, `charly
// shell`, `charly exec`, and the quadlet renderer in sdk — decides the user-namespace mapping with
// the SAME predicate, podUserNSFor (engine_ops.go). The quadlet renderer cannot import this
// package, so its arm is not re-stated here: the drift guard in volume_root_test.go compares this
// decision against `deploykit.GenerateQuadlet`'s real output for every row.

// volumeRootKeepID reports whether this deploy's runtime container is emitted with
// `--userns=keep-id:uid=<uid>,gid=<gid>`, by ANY emitter that could create it. Under keep-id the
// deploy user's host UID is mapped to the in-container UID, so the user who owns the named volume's
// root IS the runtime user and the root is writable as it stands; the reconcile cannot improve on
// that from its own standard-mapping helper — where that same host user appears as container root —
// so it steps aside rather than write an owner the keep-id runtime could not use.
//
// It IS the one decision, not a copy of it: a quadlet run mode resolves to podman, which is what
// `engine` already names, so no per-mode branch is needed.
func volumeRootKeepID(engine string, bindMounts int) bool {
	return podUserNSFor(engine, bindMounts).keepID()
}

// volumeRootReconcileArgs builds the argv of the throwaway container that gives one named volume a
// root directory the runtime user can write into. It runs as the container's root — under the
// rootless mapping that is the host user who owns the volume — because the image's own user (e.g.
// uid 1000) does not own the volume root and so cannot chown it.
//
// The command is `chown <uid>:<gid> <scratch>`, run through `--entrypoint chown`: the volume root is
// given to the deploy's RUNTIME USER directly. That is the property the deploy needs — that user
// must be able to create its own files there — and the one the measured failure lacked. It is
// deliberately NOT "copy the image directory's owner onto the root": that would reproduce the very
// state being repaired whenever the image's directory is itself root-owned, which is how the
// measured failure arose.
//
// Nothing here is passed through a shell, and that is a property of the shape of the command, not a
// quoting discipline that could be got wrong later: the argv IS the command, `chown` is the
// container's entrypoint, and its operands (`<uid>:<gid>` from two ints, and the constant scratch
// path) are the only things it is ever given. A volume name or image reference carrying `$`, a
// backtick or any other metacharacter has no shell in this container to interpret it. `--entrypoint`
// also makes the command explicit: a deploy image may define an ENTRYPOINT of its own, which would
// otherwise swallow these arguments.
//
// The one requirement on the image is therefore a `chown` — a POSIX utility present in every
// standard distribution image and in BusyBox. No shell and no GNU `--reference` are needed.
func volumeRootReconcileArgs(engine, imageRef, owner, volumeName string) []string {
	return []string{
		kit.EngineBinary(engine), "run", "--rm",
		"--user", "0",
		"-v", volumeName + ":" + volumeRootScratchPath,
		"--entrypoint", "chown",
		imageRef, owner, volumeRootScratchPath,
	}
}

// volumeRootOwner is the `chown` target for a deploy's named-volume roots, and the two arms differ
// because the two user-namespace mappings differ — MEASURED, not inferred.
//
// A DEFAULT-userns deploy maps container uid N to the parent namespace's N (the rootless mapping
// places container 0 at host 100000), so `chown <uid>:<gid>` gives the runtime user its roots.
//
// A KEEP-ID deploy maps the INVOKING USER to container 0 and shifts the rest by one in the parent:
// the uid_map inside a keep-id container read
//
//	   0          1       1000
//	1000          0          1
//	1001       1001      64536
//
// so container uid 1000 IS the parent namespace's uid 0. Chowning `1000:1000` from the reconcile
// container (which runs `--user 0` in the DEFAULT namespace) therefore lands on host 101000 — the
// keep-id container saw it as uid 999 and could NOT write (`touch: Permission denied`) — while
// `0:0` lands on host 100000, the keep-id user's own uid, and the container wrote. A SHARED volume
// makes this reachable: whichever deployment created it first decided the owner, and a root-running
// one leaves it unwritable for every keep-id deployment of the box (plugin-deploy-pod#123).
func volumeRootOwner(keepID bool, uid, gid int) string {
	if keepID {
		return "0:0"
	}
	return fmt.Sprintf("%d:%d", uid, gid)
}

// reconcileNamedVolumeRoots gives every named volume of this deploy a root directory owned by the
// deploy's runtime user, before any container is created — so the ownership is in place when the
// deploy's own `-v`/`Volume=` attach happens, whether the volume is fresh (this helper creates it)
// or already populated (the case that fails today). It runs over the served host executor; the
// plugin walks no host itself.
//
// A failure is fatal on purpose, and that is a deliberate behaviour change: an image that ships no
// `chown` now fails HERE, at `charly config`, instead of failing later as the application's own
// crash far from its cause (the measured exit=134) — or, worse, silently handing the application a
// volume the runtime user cannot write into. Failing at the point where the ownership could not be
// established is the honest outcome; the requirement it states (a POSIX `chown` in the image) is
// smaller than the one the alternative would need, since it asks for neither a shell nor a GNU
// `chown`.
func reconcileNamedVolumeRoots(ctx context.Context, ex venueExecutor, engine string, keepID bool, uid, gid int, imageRef string, volumes []deploykit.VolumeMount) error {
	if len(volumes) == 0 {
		return nil
	}
	owner := volumeRootOwner(keepID, uid, gid)
	for _, vol := range volumes {
		argv := volumeRootReconcileArgs(engine, imageRef, owner, vol.VolumeName)
		if err := venueRun(ctx, ex, shellJoin(argv), "reconcile volume root", vol.VolumeName); err != nil {
			return err
		}
	}
	return nil
}
