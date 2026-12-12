package deploypod

// volume_node.go — the written top-level `volume` node a `name` mount refers to. The node holds the
// volume's backing, so it decides where the mount's bytes live (D-VOL-2). A name with no written
// node is a generated node and keeps the defaults.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/spec/spec"
)

// hostVolumeNodes reads the local document's volume nodes. It is a package var so a unit test can
// stand in for the per-host read; with no host channel there is no local document to read.
var hostVolumeNodes = func(ctx context.Context, ex *sdk.Executor) (map[string]spec.VolumeFields, error) {
	if ex == nil {
		return nil, nil
	}
	path, err := kit.DefaultDeployConfigPath(ctx)
	if err != nil {
		return nil, fmt.Errorf("locate the local document: %w", err)
	}
	uf, ok, err := loaderkit.LoadUnifiedViaExecutor(ctx, ex, filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("read the local document's volume nodes: %w", err)
	}
	if !ok {
		return nil, nil
	}
	return volumeNodes(uf)
}

// allVolumeNodes are the project's volume nodes and the local document's, which win by name.
func allVolumeNodes(ctx context.Context, ex *sdk.Executor, project *spec.UnifiedFile) (map[string]spec.VolumeFields, error) {
	nodes, err := volumeNodes(project)
	if err != nil {
		return nil, err
	}
	local, err := hostVolumeNodes(ctx, ex)
	if err != nil {
		return nil, err
	}
	merged := map[string]spec.VolumeFields{}
	maps.Copy(merged, nodes)
	maps.Copy(merged, local)
	return merged, nil
}

// volumeNodes decodes the load's written top-level volume nodes, by name.
func volumeNodes(uf *spec.UnifiedFile) (map[string]spec.VolumeFields, error) {
	if uf == nil {
		return nil, nil
	}
	nodes := map[string]spec.VolumeFields{}
	for name, body := range uf.PluginKinds["volume"] {
		var node spec.VolumeFields
		if err := json.Unmarshal(body, &node); err != nil {
			return nil, fmt.Errorf("volume node %q: %w", name, err)
		}
		nodes[name] = node
	}
	return nodes, nil
}

// applyVolumeNode gives a `name` mount its node's backing and host path, and the stricter of the
// node's and the mount point's lease. A node field this resolver does not realize is refused, never
// ignored: an ignored `encrypted` backing would write the bytes in the clear. A node whose `lease:
// shared` meets a mount point that declares `exclusive` is refused too, naming the node and the box
// (D-VAL-18): a node only tightens a lease, never loosens it (D-VOL-6).
func applyVolumeNode(mount spec.Mount, point spec.MountPoint, nodes map[string]spec.VolumeFields, box string) (spec.Mount, spec.MountPoint, error) {
	name, _ := mount.Name.(string)
	node, written := nodes[name]
	if !written {
		return mount, point, nil
	}
	var unsupported string
	switch {
	case node.Type == deploykit.VolumeBackingEncrypted:
		unsupported = "type: encrypted"
	case node.External:
		unsupported = "external:"
	case node.From != "":
		unsupported = "from:"
	case len(node.Pull) > 0:
		unsupported = "pull:"
	case node.Config != nil:
		unsupported = "config:"
	}
	if unsupported != "" {
		return mount, point, fmt.Errorf("volume node %q: %s is not supported by the pod mount resolver", name, unsupported)
	}
	if node.Lease == deploykit.VolumeLeaseShared && effectiveLeaseMode(point.Lease) == deploykit.VolumeLeaseExclusive {
		return mount, point, fmt.Errorf("volume node %q: lease: shared loosens the exclusive lease box %q declares for this mount point; a volume node only tightens a lease (D-VOL-6)", name, box)
	}
	mount.Type, mount.Host = node.Type, node.Host
	if node.Lease == deploykit.VolumeLeaseExclusive {
		point.Lease = node.Lease
	}
	return mount, point, nil
}
