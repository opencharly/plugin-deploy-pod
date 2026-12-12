package deploypod

// volume_node.go — the written top-level `volume` node a `name` mount refers to. The node holds the
// volume's backing, so it decides where the mount's bytes live (D-VOL-2). A name with no written
// node is a generated node and keeps the defaults.

import (
	"encoding/json"
	"fmt"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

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
