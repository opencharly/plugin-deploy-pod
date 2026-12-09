package deploypod

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/opencharly/sdk"
	"github.com/opencharly/spec/spec"
)

// detect_devices.go — the GPU/device host-DETECTION leg RELOCATED from the deleted
// "pod-config-detect-devices" HostBuild seam + charly/gpu_shim.go's DetectHostDevices/EnsureCDI
// shims + charly/devices.go's LogDetectedDevices (K-wave 2 cone R3): the plugin probes the host
// peer-to-peer via InvokeProvider(verb:gpu) — the SAME dispatch the core shims made through
// hostInvokeOr (best-effort, never-fail: a probe miss degrades to a zero reply + a loud stderr
// note, matching the original detection semantics). The core gpu_shim.go keeps only the
// DetectVFIO exception leg (gpu_allocate.go's bedGPUPrereqMissing).

// gpuProbe dispatches one verb:gpu detection action and returns the reply, plus whether the
// probe ANSWERED. Never fails: an InvokeProvider error degrades to a zero reply + a loud stderr
// note (the core hostInvokeOr semantics), and the caller treats that as "no can-grant answer"
// rather than as "the host has nothing".
func gpuProbe(ctx context.Context, ex *sdk.Executor, action string) (spec.GpuProbeReply, bool) {
	var reply spec.GpuProbeReply
	if ex == nil {
		fmt.Fprintf(os.Stderr, "warning: gpu probe %s: no host reverse channel\n", action)
		return reply, false
	}
	inJSON, err := json.Marshal(spec.GpuProbeInput{Action: action})
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: gpu probe %s: %v\n", action, err)
		return reply, false
	}
	resJSON, err := ex.InvokeProvider(ctx, "verb", "gpu", sdk.OpRun, inJSON, nil, sdk.InvokeProviderOpts{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: gpu probe %s: %v\n", action, err)
		return reply, false
	}
	if len(resJSON) > 0 {
		if uerr := json.Unmarshal(resJSON, &reply); uerr != nil {
			fmt.Fprintf(os.Stderr, "warning: gpu probe %s: %v\n", action, uerr)
			return spec.GpuProbeReply{}, false
		}
	}
	return reply, true
}

// detectDevices probes the host for GPU/device nodes and logs them. It returns the detection
// reply AND whether it answered: false when --no-auto-detect skipped the probe or the probe
// failed, which the grant reads as "no can-grant answer" instead of "the host has no device"
// (D-HW-1: detection only answers whether the host CAN grant a declared need). A detected GPU
// on a CDI engine also runs the ensure-cdi probe (the pod lifecycle's resolvePodRuntimeImage
// step bundles it into the SAME call, R3 — the former seam's exact sequencing).
func detectDevices(ctx context.Context, ex *sdk.Executor, noAutoDetect bool, engine string) (spec.DetectedDevices, bool) {
	var detected spec.DetectedDevices
	answered := false
	if !noAutoDetect {
		reply, ok := gpuProbe(ctx, ex, "detect-host-devices")
		answered = ok
		if ok && reply.HostDevices != nil {
			detected = *reply.HostDevices
		}
		logDetectedDevices(detected)
	}
	if detected.GPU && engineUsesCDI(engine) {
		gpuProbe(ctx, ex, "ensure-cdi")
	}
	return detected, answered
}

// logDetectedDevices prints detected devices to stderr — relocated verbatim from
// charly/devices.go's LogDetectedDevices (its only core caller, the detect-devices seam, died
// with this cone).
func logDetectedDevices(detected spec.DetectedDevices) {
	var parts []string
	if detected.GPU {
		parts = append(parts, "NVIDIA GPU (CDI)")
	}
	if detected.AMDGPU {
		label := "AMD GPU (kfd+render)"
		if detected.AMDGFXVersion != "" {
			label = fmt.Sprintf("AMD GPU gfx %s (kfd+render)", detected.AMDGFXVersion)
		}
		parts = append(parts, label)
	}
	for _, d := range detected.Devices {
		label := d
		if d == detected.RenderNode {
			label = d + " (DRINODE)"
		}
		parts = append(parts, label)
	}
	if len(parts) > 0 {
		fmt.Fprintf(os.Stderr, "Auto-detected devices: %s\n", strings.Join(parts, ", "))
	}
}
