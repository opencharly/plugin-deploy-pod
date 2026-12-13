package deploypod

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

func volumeNodeFile(t *testing.T, name, body string) *spec.UnifiedFile {
	t.Helper()
	return &spec.UnifiedFile{PluginKinds: map[string]map[string]json.RawMessage{"volume": {name: json.RawMessage(body)}}}
}

// TestResolveDeployMounts_NamedMountTakesItsNodesBacking: a `type: bind` node places the bytes at
// its host path, where a name with no written node is a generated node with the default backing,
// `bind` at the data root's directory for its name.
func TestResolveDeployMounts_NamedMountTakesItsNodesBacking(t *testing.T) {
	f := newMountResolveFixture(t)
	host := t.TempDir()
	nodes, err := volumeNodes(volumeNodeFile(t, "models", `{"type":"bind","host":"`+host+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	mounts := map[string]spec.Mount{"m": {Path: "/models", Name: "models"}}
	for _, tc := range []struct {
		nodes map[string]spec.VolumeFields
		want  string
	}{{nodes, host + ":/models"}, {nil, filepath.Join(f.dataHome, "volume", "models") + ":/models"}} {
		rc := f.ctx(mounts, nil, false)
		rc.Volumes = tc.nodes
		got, err := resolveDeployMounts(context.Background(), rc)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(got.args, tc.want) {
			t.Errorf("nodes=%v: args = %v, want %q", tc.nodes != nil, got.args, tc.want)
		}
		got.release()
	}
}

// TestResolveDeployMounts_NodeLeaseOnlyTightens: an exclusive node refuses a second writer of a
// shared mount point (D-VOL-6).
func TestResolveDeployMounts_NodeLeaseOnlyTightens(t *testing.T) {
	for _, tc := range []struct{ node, point string }{
		{deploykit.VolumeLeaseExclusive, deploykit.VolumeLeaseShared},
	} {
		f := newMountResolveFixture(t)
		rc := f.ctx(map[string]spec.Mount{"db": {Path: "/db", Name: "db"}}, map[string]spec.MountPoint{"db": {Lease: tc.point}}, false)
		rc.Volumes = map[string]spec.VolumeFields{"db": {Lease: tc.node}}
		first, err := resolveDeployMounts(context.Background(), rc)
		if err != nil {
			t.Fatal(err)
		}
		rc.DeploymentIdentity = "other"
		_, err = resolveDeployMounts(context.Background(), rc)
		if _, ok := errors.AsType[*deploykit.VolumeLeaseConflictError](err); !ok {
			t.Errorf("node=%s point=%s: second writer err = %v, want a lease conflict", tc.node, tc.point, err)
		}
		first.release()
	}
}

// TestApplyVolumeNode_RefusesWhatItDoesNotRealize: every node field the resolver does not act on
// is an error naming it.
func TestApplyVolumeNode_RefusesWhatItDoesNotRealize(t *testing.T) {
	for want, node := range map[string]spec.VolumeFields{
		"type: encrypted": {Type: deploykit.VolumeBackingEncrypted},
		"external:":       {External: true},
		"pull:":           {Pull: []spec.Pull{map[string]any{"url": "https://example.org/f"}}},
		"config:":         {Config: map[string]any{"k": "v"}},
	} {
		_, _, err := applyVolumeNode(spec.Mount{Name: "v"}, spec.MountPoint{}, map[string]spec.VolumeFields{"v": node}, "v-box")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("node with %s: err = %v, want it named", want, err)
		}
	}
}

// TestApplyVolumeNode_RefusesALooseningLease: a node whose `lease: shared` meets a mount point that
// declares `exclusive`, or declares nothing and so takes the exclusive default, is refused naming the
// node and the box (D-VAL-18). A shared node over a shared mount point is accepted.
func TestApplyVolumeNode_RefusesALooseningLease(t *testing.T) {
	nodes := map[string]spec.VolumeFields{"db": {Lease: deploykit.VolumeLeaseShared}}
	for _, point := range []string{deploykit.VolumeLeaseExclusive, ""} {
		_, _, err := applyVolumeNode(spec.Mount{Name: "db"}, spec.MountPoint{Lease: point}, nodes, "db-box")
		if err == nil || !strings.Contains(err.Error(), `"db"`) || !strings.Contains(err.Error(), `"db-box"`) {
			t.Errorf("mount point lease %q: err = %v, want a refusal naming the node and the box", point, err)
		}
	}
	if _, _, err := applyVolumeNode(spec.Mount{Name: "db"}, spec.MountPoint{Lease: deploykit.VolumeLeaseShared}, nodes, "db-box"); err != nil {
		t.Errorf("shared node over a shared mount point: %v", err)
	}
}

// TestResolveDeployMountsForConfig_LocalDocumentNodes: a volume node written in the local document
// places the mount, and wins over the project's node of the same name.
func TestResolveDeployMountsForConfig_LocalDocumentNodes(t *testing.T) {
	host := t.TempDir()
	project := volumeNodeFile(t, "data", `{"type":"bind","host":"`+host+`"}`)
	project.SetBox("app", spec.BoxConfig{})
	stubResolvedProject(t, &spec.ResolvedProject{Boxes: map[string]spec.ResolvedBoxView{"app": {Name: "app"}}})
	saved, savedMounts := hostVolumeNodes, loadProjectMounts
	t.Cleanup(func() { hostVolumeNodes, loadProjectMounts = saved, savedMounts })
	loadProjectMounts = func(context.Context, *sdk.Executor, string, string) (map[string]spec.Mount, error) {
		return nil, nil
	}
	mount := map[string]spec.Mount{"m": {Path: "/data", Name: "data"}}
	for _, tc := range []struct {
		local map[string]spec.VolumeFields
		want  string
	}{
		{nil, host + ":/data"},
		{map[string]spec.VolumeFields{"data": {Type: deploykit.VolumeBackingNamed}}, "charly-data:/data"},
	} {
		hostVolumeNodes = func(context.Context, *sdk.Executor) (map[string]spec.VolumeFields, error) {
			return tc.local, nil
		}
		got, err := resolveDeployMountsForConfig(context.Background(), nil, nil, project, "app", "", "", true, mount, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(got.args, tc.want) {
			t.Errorf("local=%v: args = %v, want %q", tc.local != nil, got.args, tc.want)
		}
		got.release()
	}
}
