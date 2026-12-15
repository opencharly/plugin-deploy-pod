package deploypod

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/opencharly/spec/spec"
)

// TestStorePlacementsMovesANamedStoresFlagToItsNode: a flag on a mount that names a store becomes
// the store's node and leaves the name; a flag on an unnamed mount, and an encrypted one, stay.
func TestStorePlacementsMovesANamedStoresFlagToItsNode(t *testing.T) {
	placements := map[string]spec.Mount{
		"models": {Type: "bind", Host: "/srv/models"},
		"data":   {Type: "bind", Host: "/srv/data"},
		"vault":  {Type: "encrypted"},
	}
	stores := map[string]spec.Mount{"models": {Name: "shared-models"}, "vault": {Name: "shared-vault"}}
	rest, nodes, keys, err := storePlacements(placements, stores)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]spec.Mount{"models": {Name: "shared-models"}, "data": placements["data"], "vault": placements["vault"]}
	if !reflect.DeepEqual(rest, want) {
		t.Errorf("placements = %+v, want %+v", rest, want)
	}
	if !reflect.DeepEqual(nodes, map[string]spec.Mount{"shared-models": placements["models"]}) || !slices.Equal(keys, []string{"models"}) {
		t.Errorf("nodes = %+v keys = %v, want the models flag on shared-models", nodes, keys)
	}
}

// TestStorePlacementsMovesAVolumeFlagToo: `--volume` on a mount that names a store places the
// store's node as the engine volume, and leaves the name.
func TestStorePlacementsMovesAVolumeFlagToo(t *testing.T) {
	flag := spec.Mount{Type: "volume"}
	rest, nodes, keys, err := storePlacements(map[string]spec.Mount{"models": flag}, map[string]spec.Mount{"models": {Name: "shared-models"}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rest, map[string]spec.Mount{"models": {Name: "shared-models"}}) ||
		!reflect.DeepEqual(nodes, map[string]spec.Mount{"shared-models": flag}) || !slices.Equal(keys, []string{"models"}) {
		t.Errorf("rest = %+v nodes = %+v keys = %v, want the volume flag on shared-models", rest, nodes, keys)
	}
}

// TestStorePlacementsRefusesTwoBackingsForOneStore: two flags cannot give one store two backings.
func TestStorePlacementsRefusesTwoBackingsForOneStore(t *testing.T) {
	_, _, _, err := storePlacements(
		map[string]spec.Mount{"a": {Type: "bind", Host: "/a"}, "b": {Type: "bind", Host: "/b"}},
		map[string]spec.Mount{"a": {Name: "s"}, "b": {Name: "s"}})
	if err == nil || !strings.Contains(err.Error(), "placed twice") {
		t.Fatalf("err = %v, want the store refused", err)
	}
}

// TestWriteStoreNodesWritesAndUpdatesTheVolumeNode: a store's node is written with a description,
// a later placement replaces its backing and keeps its other fields, and the document's other
// nodes stay; a name another kind of node holds is refused.
func TestWriteStoreNodesWritesAndUpdatesTheVolumeNode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CHARLY_CONFIG_HOME", home)
	doc := filepath.Join(home, spec.UnifiedFileName)
	if err := os.WriteFile(doc, []byte("web:\n    pod:\n        image: web\nkept:\n    volume:\n        description: mine\n        lease: exclusive\n        type: volume\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	write := func(nodes map[string]spec.Mount) (string, error) {
		err := writeStoreNodes(context.Background(), nodes)
		data, readErr := os.ReadFile(doc)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return string(data), err
	}
	got, err := write(map[string]spec.Mount{"new": {Type: "bind", Host: "/srv/new"}, "kept": {Type: "bind", Host: "/srv/kept"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"image: web", "description: mine", "lease: exclusive", "host: /srv/kept", "The shared store new", "host: /srv/new"} {
		if !strings.Contains(got, want) {
			t.Errorf("the document lacks %q:\n%s", want, got)
		}
	}
	got, err = write(map[string]spec.Mount{"kept": {Type: "volume"}})
	if err != nil || strings.Contains(got, "/srv/kept") {
		t.Errorf("a volume placement keeps no host (err %v):\n%s", err, got)
	}
	if _, err := write(map[string]spec.Mount{"web": {Type: "bind", Host: "/x"}}); err == nil || !strings.Contains(err.Error(), "not a volume node") {
		t.Errorf("err = %v, want the pod node refused", err)
	}
}
