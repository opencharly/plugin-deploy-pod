package deploypod

// mount_fill.go — the rows of `pull:` that run in the deployment (D-PULL-1): `config` writes them
// as the deployment's fill plan, and its unit, or a direct `config` or `start`, runs `charly config fill`.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"time"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
	"github.com/opencharly/spec/storeroot"
)

// writeMountFill writes, or removes, the deployment's fill plan, and returns whether it has one and
// how long its foreground rows may take.
func writeMountFill(box, instance string, mounts []spec.MountFill) (bool, time.Duration, error) {
	stateDir, err := storeroot.Dir(storeroot.RootState)
	if err != nil {
		return false, 0, fmt.Errorf("resolve the state root: %w", err)
	}
	plan := spec.MountFillPlan{Mounts: mounts}
	if err := deploykit.WriteMountFillPlan(stateDir, kit.ContainerNameInstance(box, instance), plan); err != nil {
		return false, 0, err
	}
	timeout, err := deploykit.MountFillTimeout(plan)
	return len(mounts) > 0, timeout, err
}

// refuseUnrunFill refuses a configuration whose command rows nothing would run: the unit
// run_mode=systemd-unit renders has no hook for the fill.
func refuseUnrunFill(runMode string, mounts []spec.MountFill) error {
	if runMode == "systemd-unit" && len(mounts) > 0 {
		return fmt.Errorf("a command pull: runs from the deployment's unit, and the unit run_mode=systemd-unit renders does not run it; use run_mode=quadlet or direct")
	}
	return nil
}

// runMountFill runs the fill plan of a deployment launched without a unit to run it.
func runMountFill(charlyBin, box, instance string) error {
	cmd := exec.Command(charlyBin, fillArgv(box, instance)...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("filling the deployment's volumes: %w", err)
	}
	return nil
}

// fillArgv is the `charly config fill` command line of a deployment.
func fillArgv(box, instance string) []string {
	args := []string{"config", "fill", box}
	if instance != "" {
		args = append(args, "-i", instance)
	}
	return args
}

// startFillArgv is the fill `charly start` runs after a launch: only a direct one, since a unit
// runs its own, and only for a deployment that has a fill plan. Nil means there is nothing to run.
func startFillArgv(mode, box, instance string) ([]string, error) {
	if mode != "direct" {
		return nil, nil
	}
	stateDir, err := storeroot.Dir(storeroot.RootState)
	if err != nil {
		return nil, fmt.Errorf("resolve the state root: %w", err)
	}
	plan, err := deploykit.ReadMountFillPlan(stateDir, kit.ContainerNameInstance(box, instance))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || len(plan.Mounts) == 0 {
		return nil, err
	}
	return fillArgv(box, instance), nil
}
