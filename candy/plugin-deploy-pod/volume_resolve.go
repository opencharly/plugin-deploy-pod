package deploypod

import (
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
