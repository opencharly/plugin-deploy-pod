package deploypod

import (
	"fmt"
	"os"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// resolveDeployVolumeBacking validates a deployment's local placements against the box's declared
// volumes, then resolves the backing. The ONE seam the three config paths share.
func resolveDeployVolumeBacking(imageBox, deployName, instance string, labelVolumes []spec.VolumeMount, deployVolumes []spec.DeployVolume, encPath, volumesPath string) ([]deploykit.VolumeMount, []deploykit.ResolvedBindMount, error) {
	if err := deploykit.ValidateResolvedVolumes(imageBox, deployName, instance, labelVolumes, deployVolumes); err != nil {
		return nil, nil, err
	}
	volumes, binds := deploykit.ResolveVolumeBacking(imageBox, deployName, instance, labelVolumes, deployVolumes, encPath, volumesPath)
	return volumes, binds, nil
}

// createDerivedBindDirs creates the directory of every bind placement that names no `host`: its
// path is derived from the volumes root, so the deployment that owns the placement creates it
// before the container starts. A bind with a `host` is the operator's own path and is left as is.
func createDerivedBindDirs(deployVolumes []spec.DeployVolume, binds []deploykit.ResolvedBindMount) error {
	for _, dv := range deployVolumes {
		if dv.Type != "bind" || dv.Host != "" {
			continue
		}
		for _, bm := range binds {
			if bm.Name != dv.Name {
				continue
			}
			if err := os.MkdirAll(bm.HostPath, 0o755); err != nil {
				return fmt.Errorf("volume %q: %w", dv.Name, err)
			}
		}
	}
	return nil
}
