package deploypod

// config_resolved_need_test.go — the grant-input control for the D-NEST-7 derived need: the
// project's RESOLVED deploy node (its member tree and the need the loader derives from it) must
// reach the metadata the grant reads, even though the saved per-host entry the config run loads
// carries neither. The reverse-channel reads are stubbed; the merge under test is the shipped one.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

func TestMergeResolvedDeployOntoMetadataCarriesTheDerivedNeed(t *testing.T) {
	var derived spec.Need
	if err := json.Unmarshal([]byte(`{"device":{"fuse":{}, "tun":{}}}`), &derived); err != nil {
		t.Fatalf("build the derived need: %v", err)
	}
	resolved := spec.DeployNode{Target: "pod", Need: derived}
	resolved.Member = []spec.Member{{Name: "child", Position: spec.PositionInSubstrate, Node: &spec.Deploy{Target: "pod"}}}

	oldDir, oldTree := projectDirForRead, projectDeployTreeFor
	projectDirForRead = func(context.Context, *sdk.Executor, string) (string, error) { return "/project", nil }
	projectDeployTreeFor = func(context.Context, *sdk.Executor, string) (map[string]deploykit.DeployNode, error) {
		return map[string]deploykit.DeployNode{"web": resolved}, nil
	}
	defer func() { projectDirForRead, projectDeployTreeFor = oldDir, oldTree }()

	var meta spec.BoxMetadata
	if err := mergeResolvedDeployOntoMetadata(context.Background(), nil, &meta, "web", ""); err != nil {
		t.Fatalf("merge the resolved deploy: %v", err)
	}
	for _, want := range []string{"fuse", "tun"} {
		if _, ok := meta.Need.Device[want]; !ok {
			t.Fatalf("the resolved node's derived need did not reach the grant input: %+v", meta.Need.Device)
		}
	}
}
