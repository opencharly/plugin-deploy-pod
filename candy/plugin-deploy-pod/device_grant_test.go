package deploypod

import (
	"strings"
	"testing"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// gpuNeed is the anonymous map type spec.Need.Gpu generates, named once for the table below.
type gpuNeed = map[string]struct {
	Memory    spec.Size `yaml:"memory,omitempty" json:"memory,omitempty"`
	Exclusive bool      `yaml:"exclusive,omitempty" json:"exclusive"`
}

// deviceNeed is the anonymous map type spec.Need.Device generates.
type deviceNeed = map[string]struct {
	Exclusive bool `yaml:"exclusive,omitempty" json:"exclusive"`
}

func needWith(gpu gpuNeed, device deviceNeed) *spec.Need {
	return &spec.Need{Gpu: gpu, Device: device}
}

// deploykitQuadlet renders the unit a grant produces, through the SAME deploykit renderer the
// config path writes.
func deploykitQuadlet(t *testing.T, nvidia bool, security spec.SecurityConfig) string {
	t.Helper()
	return deploykit.GenerateQuadlet(deploykit.QuadletConfig{
		BoxName: "box", Instance: "inst", ImageRef: "img", UID: 1000, GID: 1000,
		GPU: nvidia, Security: security,
	})
}

// TestHostDeviceGrantGrantsOnlyADeclaredNeed is the C8 control for D-HW-1: a deployment with no
// need gets NOTHING, and each declared need maps to exactly one grant. It fails on a tree where
// the grant is detection's whole reply, and passes only when detection answers can-grant and the
// device list stays out of the grant.
func TestHostDeviceGrantGrantsOnlyADeclaredNeed(t *testing.T) {
	nvidiaHost := spec.DetectedDevices{GPU: true, Devices: []string{"/dev/dri/renderD128", "/dev/kvm", "/dev/fuse", "/dev/net/tun"}}
	amdHost := spec.DetectedDevices{AMDGPU: true, AMDGFXVersion: "10.3.0", RenderNode: "/dev/dri/renderD129", Devices: []string{"/dev/dri/renderD129", "/dev/kfd", "/dev/kvm"}}
	emptyHost := spec.DetectedDevices{Devices: []string{"/dev/kvm", "/dev/fuse", "/dev/net/tun"}}

	cases := []struct {
		name      string
		need      *spec.Need
		host      spec.DetectedDevices
		answered  bool
		wantNVID  bool
		wantDevs  []string
		wantError string
	}{
		{name: "no need at all", need: nil, host: nvidiaHost, answered: true},
		{name: "empty need", need: &spec.Need{}, host: nvidiaHost, answered: true},
		{name: "gpu any on an nvidia host", need: needWith(gpuNeed{}, nil), host: nvidiaHost, answered: true, wantNVID: true},
		{name: "gpu any on an amd host", need: needWith(gpuNeed{}, nil), host: amdHost, answered: true, wantDevs: []string{"amd.com/gpu=all"}},
		{name: "gpu any on a host with no gpu", need: needWith(gpuNeed{}, nil), host: emptyHost, answered: true, wantError: "the host grants none"},
		{name: "gpu any with no detection answer", need: needWith(gpuNeed{}, nil), host: spec.DetectedDevices{}, answered: false, wantNVID: true},
		{name: "gpu nvidia declared", need: needWith(gpuNeed{"nvidia": {}}, nil), host: nvidiaHost, answered: true, wantNVID: true},
		{name: "gpu nvidia on an amd host", need: needWith(gpuNeed{"nvidia": {}}, nil), host: amdHost, answered: true, wantError: "no nvidia GPU"},
		{name: "gpu amd declared", need: needWith(gpuNeed{"amd": {}}, nil), host: amdHost, answered: true, wantDevs: []string{"amd.com/gpu=all"}},
		{name: "gpu amd on an nvidia host", need: needWith(gpuNeed{"amd": {}}, nil), host: nvidiaHost, answered: true, wantError: "no AMD GPU"},
		{name: "both vendors declared", need: needWith(gpuNeed{"nvidia": {}, "amd": {}}, nil), host: spec.DetectedDevices{GPU: true, AMDGPU: true}, answered: true, wantNVID: true, wantDevs: []string{"amd.com/gpu=all"}},
		{name: "device kvm declared", need: needWith(nil, deviceNeed{"kvm": {}}), host: emptyHost, answered: true, wantDevs: []string{"/dev/kvm"}},
		{name: "device kvm the host lacks", need: needWith(nil, deviceNeed{"kvm": {}}), host: spec.DetectedDevices{}, answered: true, wantError: "no such device"},
		{name: "fuse and tun for a nesting parent", need: needWith(nil, deviceNeed{"fuse": {}, "tun": {}}), host: emptyHost, answered: true, wantDevs: []string{"/dev/fuse", "/dev/net/tun"}},
		{name: "render maps to the detected render node", need: needWith(nil, deviceNeed{"render": {}}), host: nvidiaHost, answered: true, wantDevs: []string{"/dev/dri"}},
		{name: "render with no render node", need: needWith(nil, deviceNeed{"render": {}}), host: emptyHost, answered: true, wantError: "no such device"},
		{name: "device as declared with no detection answer", need: needWith(nil, deviceNeed{"kvm": {}}), host: spec.DetectedDevices{}, answered: false, wantDevs: []string{"/dev/kvm"}},
		{name: "gpu and device needs union", need: needWith(gpuNeed{"nvidia": {}}, deviceNeed{"kvm": {}}), host: nvidiaHost, answered: true, wantNVID: true, wantDevs: []string{"/dev/kvm"}},
		{name: "intel cannot be answered by detection", need: needWith(gpuNeed{"intel": {}}, nil), host: nvidiaHost, answered: true, wantError: "cannot answer for intel"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			grant, err := hostDeviceGrant(tc.need, tc.host, tc.answered)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("hostDeviceGrant() error = %v, want one containing %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("hostDeviceGrant() error = %v", err)
			}
			if grant.NVIDIA != tc.wantNVID {
				t.Errorf("grant.NVIDIA = %v, want %v", grant.NVIDIA, tc.wantNVID)
			}
			if strings.Join(grant.Devices, ",") != strings.Join(tc.wantDevs, ",") {
				t.Errorf("grant.Devices = %v, want %v", grant.Devices, tc.wantDevs)
			}
		})
	}
}

// TestGrantedUnitCarriesNoBlanketSecurity pins the emitted artifact: a needless deployment's
// unit has no AddDevice, no GroupAdd and no GPU auto-env, while a declared nvidia need gets
// exactly the stock CDI device.
func TestGrantedUnitCarriesNoBlanketSecurity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		need  *spec.Need
		host  spec.DetectedDevices
		nvid  bool
		devs  []string
		bad   []string
		needs []string
	}{
		{
			name: "needless deployment on a GPU host",
			host: spec.DetectedDevices{GPU: true, AMDGPU: true, RenderNode: "/dev/dri/renderD128", Devices: []string{"/dev/kvm", "/dev/vhost-net", "/dev/fuse", "/dev/net/tun", "/dev/hwrng", "/dev/dri/renderD128", "/dev/kfd"}},
			bad:  []string{"AddDevice=", "GroupAdd=", "HSA_OVERRIDE_GFX_VERSION", "DRINODE", "DRI_NODE"},
		},
		{
			name:  "declared nvidia need",
			need:  needWith(gpuNeed{"nvidia": {}}, nil),
			host:  spec.DetectedDevices{GPU: true, AMDGPU: true, RenderNode: "/dev/dri/renderD128"},
			nvid:  true,
			needs: []string{"AddDevice=nvidia.com/gpu=all"},
			bad:   []string{"GroupAdd=", "HSA_OVERRIDE_GFX_VERSION", "DRINODE", "DRI_NODE"},
		},
		{
			name:  "declared amd need",
			need:  needWith(gpuNeed{"amd": {}}, nil),
			host:  spec.DetectedDevices{AMDGPU: true, RenderNode: "/dev/dri/renderD129"},
			needs: []string{"AddDevice=amd.com/gpu=all"},
			bad:   []string{"GroupAdd=", "HSA_OVERRIDE_GFX_VERSION", "DRINODE", "DRI_NODE"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant, err := hostDeviceGrant(tc.need, tc.host, true)
			if err != nil {
				t.Fatalf("hostDeviceGrant: %v", err)
			}
			security := spec.SecurityConfig{Devices: grant.Devices}
			unit := deploykitQuadlet(t, grant.NVIDIA, security)
			for _, want := range tc.needs {
				if !strings.Contains(unit, want) {
					t.Errorf("unit lacks %q:\n%s", want, unit)
				}
			}
			for _, bad := range tc.bad {
				if strings.Contains(unit, bad) {
					t.Errorf("unit carries %q:\n%s", bad, unit)
				}
			}
		})
	}
}
