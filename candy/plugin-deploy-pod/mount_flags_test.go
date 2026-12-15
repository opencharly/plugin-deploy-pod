package deploypod

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// TestMountPlacements pins the command-line layer of the `mount:` map (DESIGN §14.5): each flag
// form and the environment variable parse to one entry, the first placement of a name wins, the
// variable is read only when no flag places anything, and a name or type outside the vocabulary
// is refused where it is parsed.
func TestMountPlacements(t *testing.T) {
	t.Setenv("CHARLY_VOLUMES_FLAG_BOX", "envvol:bind:/srv/env, envnamed")
	tests := []struct {
		name   string
		volume []string
		bind   []string
		enc    []string
		box    string
		want   map[string]spec.Mount
	}{
		{name: "nothing places nothing", box: "other-box"},
		{name: "a placement with no type leaves the default to the schema", volume: []string{"data"}, box: "other-box", want: map[string]spec.Mount{"data": {}}},
		{name: "volume names the engine backing", volume: []string{"data:volume"}, box: "other-box", want: map[string]spec.Mount{"data": {Type: "volume"}}},
		{name: "bind with a host", volume: []string{"data:bind:/srv/data"}, box: "other-box", want: map[string]spec.Mount{"data": {Type: "bind", Host: "/srv/data"}}},
		{name: "encrypt is the short word for encrypted", volume: []string{"data:encrypt"}, box: "other-box", want: map[string]spec.Mount{"data": {Type: "encrypted"}}},
		{name: "bind flag with a host", bind: []string{"data=/srv/data"}, box: "other-box", want: map[string]spec.Mount{"data": {Type: "bind", Host: "/srv/data"}}},
		{name: "bind flag with no host derives it", bind: []string{"data"}, box: "other-box", want: map[string]spec.Mount{"data": {Type: "bind"}}},
		{name: "encrypt flag", enc: []string{"vault"}, box: "other-box", want: map[string]spec.Mount{"vault": {Type: "encrypted"}}},
		{name: "the first placement of a name wins", volume: []string{"data:bind:/a"}, bind: []string{"data=/b"}, enc: []string{"data"}, box: "other-box", want: map[string]spec.Mount{"data": {Type: "bind", Host: "/a"}}},
		{name: "the variable places when no flag does", box: "flag-box", want: map[string]spec.Mount{"envvol": {Type: "bind", Host: "/srv/env"}, "envnamed": {}}},
		{name: "a flag silences the variable", volume: []string{"data"}, box: "flag-box", want: map[string]spec.Mount{"data": {}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mountPlacements(tt.volume, tt.bind, tt.enc, tt.box)
			if err != nil {
				t.Fatalf("mountPlacements: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("placements = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestMountPlacementsRefuses(t *testing.T) {
	for _, tt := range []struct {
		name   string
		volume []string
		bind   []string
		want   string
	}{
		{"a type outside the vocabulary", []string{"data:tmpfs"}, nil, "not one of volume, bind, encrypted"},
		{"a name that is not kebab-case", []string{"Data_1"}, nil, "kebab-case"},
		{"a bind name that is not kebab-case", nil, []string{"My Data=/x"}, "kebab-case"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := mountPlacements(tt.volume, tt.bind, nil, "other-box")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

// The layer merges over the deployment's map per key through the one overlay merge: the placement
// supplies `type` and `host`, the map keeps its `path`, and a name only the layer names is added.
func TestLayerMountPlacements(t *testing.T) {
	mounts := map[string]spec.Mount{"vault": {Path: "/vault"}, "cache": {Path: "/cache"}}
	got := layerMountPlacements(mounts, map[string]spec.Mount{"vault": {Type: "bind", Host: "/srv/vault"}, "extra": {Type: "encrypted"}})
	want := map[string]spec.Mount{
		"vault": {Path: "/vault", Type: "bind", Host: "/srv/vault"},
		"cache": {Path: "/cache"},
		"extra": {Type: "encrypted"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("layered = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(mounts, map[string]spec.Mount{"vault": {Path: "/vault"}, "cache": {Path: "/cache"}}) {
		t.Fatalf("the deployment's map was mutated: %+v", mounts)
	}
	if got := layerMountPlacements(mounts, nil); !reflect.DeepEqual(got, mounts) {
		t.Fatalf("a nil layer changed the map: %+v", got)
	}
}

// What a run persists is what earlier runs persisted with this run's placements layered over it;
// a run that places nothing persists nothing, which leaves the entry's `mount:` untouched.
func TestPersistedPlacements(t *testing.T) {
	dc := &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{
		spec.DeployKey("pbox", ""): {Mount: map[string]spec.Mount{"old": {Type: "bind", Host: "/old"}, "vault": {Type: "volume"}}},
	}}
	if got := persistedPlacements(dc, "pbox", "", nil, nil); got != nil {
		t.Fatalf("no placements must persist nothing, got %+v", got)
	}
	got := persistedPlacements(dc, "pbox", "", map[string]spec.Mount{"vault": {Type: "encrypted"}}, nil)
	want := map[string]spec.Mount{"old": {Type: "bind", Host: "/old"}, "vault": {Type: "encrypted"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("persisted = %+v, want %+v", got, want)
	}
	if got := persistedPlacements(nil, "pbox", "", map[string]spec.Mount{"v": {Type: "bind"}}, nil); !reflect.DeepEqual(got, map[string]spec.Mount{"v": {Type: "bind"}}) {
		t.Fatalf("with no per-host document the placements are the whole map, got %+v", got)
	}
}

// A label volume at a guest path the map renders is left to the map (one mount per guest path);
// the label's own `~/` spelling is expanded with the box user's home before the comparison.
func TestWithoutMountedPaths(t *testing.T) {
	label := []spec.VolumeMount{
		{VolumeName: "charly-x-models", ContainerPath: "~/.ollama"},
		{VolumeName: "charly-x-work", ContainerPath: "/work"},
	}
	d := &deployMounts{targets: []string{"/home/user/.ollama"}}
	got := withoutMountedPaths(label, d, "/home/user")
	if len(got) != 1 || got[0].ContainerPath != "/work" {
		t.Fatalf("kept = %+v, want only /work", got)
	}
	if got := withoutMountedPaths(label, &deployMounts{}, "/home/user"); len(got) != 2 {
		t.Fatalf("a map that renders nothing must keep every label volume, got %+v", got)
	}
	if got := withoutMountedPaths(label, nil, "/home/user"); len(got) != 2 {
		t.Fatalf("no map must keep every label volume, got %+v", got)
	}
}

// The production entry layers the placements over the project's map: a bind placement over a
// `path`-only entry renders the host directory at the entry's guest path, and the rendered guest
// path is reported so the label chain leaves it alone.
func TestResolveDeployMountsForConfig_LayersPlacements(t *testing.T) {
	f := newMountResolveFixture(t)
	t.Setenv("CHARLY_DATA_HOME", f.dataHome)
	t.Setenv("CHARLY_RUNTIME_DIR", f.runtimeDir)
	t.Setenv("CHARLY_STATE_HOME", f.stateDir)
	orig := loadProjectMounts
	t.Cleanup(func() { loadProjectMounts = orig })
	loadProjectMounts = func(context.Context, *sdk.Executor, string, string) (map[string]spec.Mount, error) {
		return map[string]spec.Mount{"vault": {Path: "/vault"}}, nil
	}
	stubResolvedProject(t, &spec.ResolvedProject{Boxes: map[string]spec.ResolvedBoxView{"outer": {Name: "outer"}}})
	uf := &spec.UnifiedFile{Candy: map[string]json.RawMessage{}}
	uf.SetBox("outer", spec.BoxConfig{})
	host := filepath.Join(t.TempDir(), "vault-src")

	got, err := resolveDeployMountsForConfig(context.Background(), nil, nil, uf, "outer", "", "/home/user", true, map[string]spec.Mount{"vault": {Type: "bind", Host: spec.HostPath(host)}}, nil)
	if err != nil {
		t.Fatalf("resolveDeployMountsForConfig: %v", err)
	}
	defer got.release()
	if len(got.args) != 1 || !strings.HasPrefix(got.args[0], host+":/vault") {
		t.Fatalf("args = %v, want one starting %q (the placement's host at the map's path)", got.args, host+":/vault")
	}
	if !reflect.DeepEqual(got.targets, []string{"/vault"}) {
		t.Fatalf("targets = %v, want [/vault]", got.targets)
	}
	if _, err := os.Stat(host); err == nil {
		t.Fatalf("a render-only resolve created the bind source %s", host)
	}

	none, err := resolveDeployMountsForConfig(context.Background(), nil, nil, uf, "outer", "", "/home/user", true, nil, nil)
	if err != nil {
		t.Fatalf("resolveDeployMountsForConfig without placements: %v", err)
	}
	if len(none.args) != 1 || strings.HasPrefix(none.args[0], host) {
		t.Fatalf("without placements the entry stays a named volume, got %v", none.args)
	}
}
