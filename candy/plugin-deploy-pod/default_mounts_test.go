package deploypod

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// The first write of a deployment no document holds records the named stores core resolved for
// its box, from a document that imports the project; a flag's own placement of a key wins.
func TestDefaultStoreMountsRecordsTheNamedStoresCoreResolves(t *testing.T) {
	origConnect, origLoad := projectConnect, loadUnifiedForBox
	t.Cleanup(func() { projectConnect, loadUnifiedForBox = origConnect, origLoad })
	projectConnect = func(_ context.Context, _ *sdk.Executor, _ string, pre *spec.DeployPluginsConnectReply) error {
		pre.Dir = "/proj"
		return nil
	}
	var doc string
	loadUnifiedForBox = func(_ context.Context, _ *sdk.Executor, dir string) (*spec.UnifiedFile, bool, error) {
		data, err := os.ReadFile(filepath.Join(dir, spec.UnifiedFileName))
		if err != nil {
			t.Fatal(err)
		}
		doc = string(data)
		return &spec.UnifiedFile{Deploy: map[string]spec.DeployNode{"probe": {Mount: map[string]spec.Mount{
			"models": {Name: "shared-models"},
			"state":  {},
		}}}}, true, nil
	}
	project := &spec.UnifiedFile{Namespaces: map[string]*spec.UnifiedFile{"ns": {Box: spec.BoxMap{"app": {}}}}}

	got, err := defaultStoreMounts(context.Background(), nil, project, "app", "ns.app")
	if err != nil {
		t.Fatal(err)
	}
	if want := (map[string]spec.Mount{"models": {Name: "shared-models"}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("default stores = %+v, want %+v", got, want)
	}
	for _, line := range []string{`- project: "/proj/charly.yml"`, "image: project.ns.app"} {
		if !strings.Contains(doc, line) {
			t.Fatalf("the document core resolves lacks %q:\n%s", line, doc)
		}
	}
	placed := withDefaultStores(map[string]spec.Mount{"models": {Type: "bind", Host: "/mine"}}, got)
	if placed["models"].Host != "/mine" || placed["models"].Name != nil {
		t.Fatalf("a flag's placement must win over the default, got %+v", placed["models"])
	}

	// A registry reference is no box of the project: nothing is loaded and nothing is recorded.
	doc = ""
	got, err = defaultStoreMounts(context.Background(), nil, project, "x", "ghcr.io/o/app:1")
	if err != nil || len(got) != 0 || doc != "" {
		t.Fatalf("a reference the project does not hold: got %+v, err %v, loaded %q", got, err, doc)
	}
}

// Only a volume the entry places nowhere (`{}` places nothing) and that neither the engine nor a
// directory holds takes a default store; a project deployment matches exactly.
func TestUnstoredVolumesLeavesPlacedAndExistingOnes(t *testing.T) {
	meta := &spec.BoxMetadata{Box: "app", Volume: []spec.VolumeMount{
		{VolumeName: "charly-app-new", ContainerPath: "/new"},
		{VolumeName: "charly-app-kept", ContainerPath: "/kept"},
		{VolumeName: "charly-app-placed", ContainerPath: "/placed"},
		{VolumeName: "charly-app-empty", ContainerPath: "/empty"},
		{VolumeName: "charly-app-dir", ContainerPath: "/dir"},
	}}
	dataHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataHome, "volume", deploykit.DeploymentVolumeIdentity("app", "")+"--dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	venue := &captureVenue{out: "charly-app-kept\nunrelated\n"}
	entry := spec.DeployNode{Mount: map[string]spec.Mount{"placed": {Type: "bind", Host: "/h"}, "empty": {}}}
	got, err := unstoredVolumes(context.Background(), venue, "podman", dataHome, meta, "app", "", entry)
	if err != nil {
		t.Fatal(err)
	}
	if want := (map[string]bool{"new": true, "empty": true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("unstored = %v, want %v (script %q)", got, want, venue.script)
	}
	project := &spec.UnifiedFile{Deploy: map[string]spec.DeployNode{"bed": {}}}
	if !projectDeclares(project, "bed", "") || projectDeclares(project, "bed", "two") {
		t.Fatal("a project deployment must match exactly")
	}
}

type captureVenue struct{ out, script string }

func (v *captureVenue) VenueCapture(_ context.Context, script string) (string, error) {
	v.script = script
	return v.out, nil
}

func (v *captureVenue) VenueRunSilent(context.Context, string) error { return nil }

// An instance's reference is its base entry's image; the image's recorded box stands in for it.
func TestStoreBoxFallsBackToTheImagesBox(t *testing.T) {
	project := &spec.UnifiedFile{Box: spec.BoxMap{"app": {}}, Namespaces: map[string]*spec.UnifiedFile{"ns": {Box: spec.BoxMap{"lib": {}}}}}
	for ref, want := range map[string]string{"app": "app", "ns.lib": "ns.lib", "localhost/app:2026.1": "app"} {
		if got := storeBox(project, ref, "app"); got != want {
			t.Errorf("storeBox(%q) = %q, want %q", ref, got, want)
		}
	}
}

// A project that does not load fails `config`, naming the deployment and the cause.
func TestConfigProjectFailsWhenTheProjectDoesNotLoad(t *testing.T) {
	origConnect, origLoad := projectConnect, loadUnifiedForBox
	t.Cleanup(func() { projectConnect, loadUnifiedForBox = origConnect, origLoad })
	projectConnect = func(_ context.Context, _ *sdk.Executor, _ string, pre *spec.DeployPluginsConnectReply) error {
		pre.Dir = "/proj"
		return nil
	}
	loadUnifiedForBox = func(context.Context, *sdk.Executor, string) (*spec.UnifiedFile, bool, error) {
		return nil, false, errors.New("field not allowed")
	}
	uf, ok, err := configProject(context.Background(), nil, "app")
	if uf != nil || ok || err == nil || !strings.Contains(err.Error(), `deploy "app"`) || !strings.Contains(err.Error(), "field not allowed") {
		t.Fatalf("configProject = %v, %v, %v", uf, ok, err)
	}
}
