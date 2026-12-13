package deploypod

// lease_start.go — the launches that must hold D-VOL-6's writer lease themselves. A unit deploy
// holds it through its generated holder unit; a direct launch and the start of a direct-deploy
// container wrap the engine command, whose `wait` keeps the locks until the container ends; a
// one-off shell runs in the foreground under the same locks.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// leasedRun is the engine launch argv of a deployment, holding its exclusive leases when it has any.
func leasedRun(box, instance string, locks []string, engine string, run []string) []string {
	if len(locks) == 0 {
		return run
	}
	return deploykit.VolumeLeaseStartArgv(deploykit.DeploymentVolumeIdentity(box, instance), locks, engine, kit.ContainerNameInstance(box, instance), run)
}

// leasedShell is the run argv of a one-off shell container, holding the deployment's exclusive
// leases until the shell ends; the holder names the shell, so a refusal tells it from the container.
func leasedShell(box, instance string, locks, run []string) []string {
	if len(locks) == 0 {
		return run
	}
	return deploykit.VolumeLeaseRunArgv(deploykit.DeploymentVolumeIdentity(box, instance)+" (shell)", locks, run)
}

// leaseUnitPath is the holder unit of a deployment's container unit.
func leaseUnitPath(container string) (string, error) {
	dir, err := kit.SystemdUserDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, deploykit.VolumeLeaseServiceName(container)), nil
}

// writeLeaseUnit writes the holder unit of a config that leases volumes and removes the one of a
// config that no longer does; it returns the written path, empty when there is none.
func writeLeaseUnit(cfg deploykit.QuadletConfig) (string, error) {
	container := kit.ContainerNameInstance(cfg.BoxName, cfg.Instance)
	path, err := leaseUnitPath(container)
	if err != nil {
		return "", err
	}
	if len(cfg.LeaseLocks) == 0 {
		_, err := removeLeaseUnit(container)
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("creating the systemd user directory: %w", err)
	}
	unit := deploykit.GenerateVolumeLeaseUnit(container, deploykit.DeploymentVolumeIdentity(cfg.BoxName, cfg.Instance), cfg.LeaseLocks)
	if err := os.WriteFile(path, []byte(unit), 0o600); err != nil {
		return "", fmt.Errorf("writing the volume lease unit: %w", err)
	}
	return path, nil
}

// removeLeaseUnit deletes the holder unit of a container unit, reporting whether there was one.
func removeLeaseUnit(container string) (bool, error) {
	path, err := leaseUnitPath(container)
	if err != nil {
		return false, err
	}
	if err := os.Remove(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("removing %s: %w", path, err)
	}
	return true, nil
}

// dropLeaseUnit removes a torn-down deployment's holder unit and tells systemd it is gone.
func dropLeaseUnit(container string) error {
	removed, err := removeLeaseUnit(container)
	if err != nil || !removed {
		return err
	}
	if out, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload after removing the lease unit of %s: %w: %s", container, err, out)
	}
	return nil
}

// leaseStartPlan prepares the start of a configured deployment: where it leases volumes, the mounts
// are resolved first, so a volume another deployment writes is refused by name here and not as a
// failed unit dependency; and the `engine start` of a direct-deploy container takes the leases.
func leaseStartPlan(ctx context.Context, ex *sdk.Executor, box, instance string, rt *kit.ResolvedRuntime, plan *spec.PodLifecyclePlan) error {
	if !plan.DirectDeploy {
		path, err := leaseUnitPath(plan.ContainerName)
		if err != nil {
			return err
		}
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	img, err := resolvePodRuntimeImage(ctx, ex, box, instance, "", rt, false, nil, nil)
	if err != nil {
		return err
	}
	if plan.DirectDeploy && len(img.leaseLocks) > 0 {
		plan.Mode = "direct"
		plan.RunArgv = leasedRun(box, instance, img.leaseLocks, plan.EngineBin, []string{plan.EngineBin, "start", plan.ContainerName})
	}
	return nil
}
