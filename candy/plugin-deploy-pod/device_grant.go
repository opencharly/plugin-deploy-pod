package deploypod

// device_grant.go — the host-device GRANT a pod emits from its stack's DECLARED need
// (D-HW-1, D-CAP-6, D-HW-9). It replaces the blanket "grant every detected host device"
// mechanism: detection now answers only whether the host CAN grant a declared need
// (D-HW-3), and a deployment with no need is granted nothing.

import (
	"fmt"
	"sort"
	"strings"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/climodel"
	"github.com/opencharly/spec/spec"
)

// cdiDeviceByVendor spells each gpu vendor of spec's `_gpu` vocabulary as the CDI device the
// engine injects. The vendor WORD is spec's (capability.cue `_gpu`); only this plugin knows the
// CDI device name. NVIDIA's name is also the engine's own GPU form (kit.GPURunArgs / the quadlet
// `GPU` fact), so it rides deviceGrant.NVIDIA and not the raw device list.
var cdiDeviceByVendor = map[string]string{
	"nvidia": "nvidia.com/gpu=all",
	"amd":    "amd.com/gpu=all",
	"intel":  "intel.com/gpu=all",
}

// deviceGrant is what a deployment is granted from its declared need. NVIDIA rides the engine's
// GPU passthrough form (the quadlet `GPU` fact / kit.GPURunArgs, which is `--device
// nvidia.com/gpu=all` on podman and `--gpus all` on docker/nerdctl); every other grant — the
// AMD/Intel CDI device and the native node of a `device:` need — rides Security.Devices, the one
// channel every emitter already writes as `AddDevice=` / `--device`.
type deviceGrant struct {
	NVIDIA  bool
	Devices []string
}

// hostDeviceGrant computes the grant for need. detectionAnswered is false when detection was
// skipped (--no-auto-detect) or the probe could not answer; in that case the declared need is
// emitted as written, because there is no can-grant answer to refuse on. When detection DID
// answer, a declared need the host cannot satisfy fails here, before anything is realized
// (D-HW-3).
func hostDeviceGrant(need *spec.Need, detected spec.DetectedDevices, detectionAnswered bool) (deviceGrant, error) {
	var grant deviceGrant
	if need == nil {
		return grant, nil
	}
	gpu, err := gpuNeedGrant(need, detected, detectionAnswered)
	if err != nil {
		return deviceGrant{}, err
	}
	grant.NVIDIA = gpu.NVIDIA
	grant.Devices = append(grant.Devices, gpu.Devices...)
	devices, err := deviceNeedGrant(need, detected, detectionAnswered)
	if err != nil {
		return deviceGrant{}, err
	}
	grant.Devices = deploykit.AppendUnique(grant.Devices, devices...)
	return grant, nil
}

// gpuNeedGrant grants a `gpu` need: the vendor CDI device(s) the stack declares, or — for a
// vendorless `gpu: {}` (D-HW-9) — the vendor the host actually has. It grants NOTHING else: no
// keep-groups, no raw /dev/dri or /dev/kfd nodes and no DRINODE/HSA environment, because R1A
// measured that the vendor CDI device alone is sufficient on podman.
func gpuNeedGrant(need *spec.Need, detected spec.DetectedDevices, detectionAnswered bool) (deviceGrant, error) {
	var grant deviceGrant
	if need.Gpu == nil {
		return grant, nil
	}
	vendors := make([]string, 0, len(need.Gpu))
	for vendor := range need.Gpu {
		vendors = append(vendors, vendor)
	}
	sort.Strings(vendors)
	if len(vendors) == 0 {
		// `gpu: {}` names no vendor: any GPU the host has satisfies it (D-HW-9). With no
		// detection answer there is nothing to choose by, so the engine's stock CDI vendor
		// (NVIDIA) is the grant, as it was the default before the need model.
		switch {
		case !detectionAnswered:
			grant.NVIDIA = true
		case detected.GPU:
			grant.NVIDIA = true
		case detected.AMDGPU:
			grant.Devices = append(grant.Devices, cdiDeviceByVendor["amd"])
		default:
			return deviceGrant{}, fmt.Errorf("the deployment needs a gpu but the host grants none (D-HW-1, D-HW-3)")
		}
		return grant, nil
	}
	for _, vendor := range vendors {
		switch vendor {
		case "nvidia":
			if detectionAnswered && !detected.GPU {
				return deviceGrant{}, fmt.Errorf("the deployment needs an nvidia gpu but the host grants no nvidia GPU (D-HW-1, D-HW-3)")
			}
			grant.NVIDIA = true
		case "amd":
			if detectionAnswered && !detected.AMDGPU {
				return deviceGrant{}, fmt.Errorf("the deployment needs an amd gpu but the host grants no AMD GPU (D-HW-1, D-HW-3)")
			}
			grant.Devices = append(grant.Devices, cdiDeviceByVendor["amd"])
		case "intel":
			if detectionAnswered {
				// DetectedDevices carries facts for NVIDIA and AMD only; it cannot answer for an
				// Intel GPU, and injecting a CDI device nothing verified is exactly the
				// detection-decides-the-grant shape D-HW-1 forbids. opencharly/plugin-deploy-pod#133
				// files the probe gap; until it lands an intel gpu need is refused honestly.
				return deviceGrant{}, fmt.Errorf("the deployment needs an intel gpu, but host GPU detection cannot answer for intel (D-HW-3); the check needs a detection fact this build lacks")
			}
			grant.Devices = append(grant.Devices, cdiDeviceByVendor["intel"])
		default:
			return deviceGrant{}, fmt.Errorf("the deployment needs gpu vendor %q, which is not a gpu word (D-HW-9)", vendor)
		}
	}
	return grant, nil
}

// deviceNeedGrant grants each `device:` need as the native node spec's `_device` table names
// (D-HW-5: the path lives in the vocabulary table, never a second Go copy). Detection only
// confirms the host has the node (D-HW-3); it never decides the grant.
func deviceNeedGrant(need *spec.Need, detected spec.DetectedDevices, detectionAnswered bool) ([]string, error) {
	if len(need.Device) == 0 {
		return nil, nil
	}
	words := make([]string, 0, len(need.Device))
	for word := range need.Device {
		words = append(words, word)
	}
	sort.Strings(words)
	var devices []string
	for _, word := range words {
		native, err := climodel.Native("_device", word)
		if err != nil {
			return nil, fmt.Errorf("device need %q: %w", word, err)
		}
		if detectionAnswered && !hostHasDevice(word, native, detected) {
			return nil, fmt.Errorf("the deployment needs device %q (%s) but the host has no such device (D-HW-1, D-HW-3)", word, native)
		}
		devices = deploykit.AppendUnique(devices, native)
	}
	return devices, nil
}

// hostHasDevice answers whether the host detection saw a `device:` word's native node. The
// `render` word's native is the /dev/dri DIRECTORY, so any render node beneath it answers; the
// probe's RenderNode is the same fact spelled directly.
func hostHasDevice(word, native string, detected spec.DetectedDevices) bool {
	if word == "render" {
		if detected.RenderNode != "" {
			return true
		}
		for _, device := range detected.Devices {
			if strings.HasPrefix(device, native+"/") {
				return true
			}
		}
		return false
	}
	for _, device := range detected.Devices {
		if device == native {
			return true
		}
	}
	return false
}
