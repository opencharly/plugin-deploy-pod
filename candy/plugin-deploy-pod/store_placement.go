package deploypod

// A named store's backing is its `volume` node's (D-VOL-2), so a placement flag on a mount that
// names a store is written to that node, which every deployment naming it reads, and the
// deployment's own mount keeps the name alone.

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/perhost"
	"github.com/opencharly/spec/spec"
	"gopkg.in/yaml.v3"
)

// placesStore reports whether a flag's placement is one a `volume` node can hold. An `encrypted`
// placement stays on the deployment: the mount resolver realizes no encrypted node.
func placesStore(m spec.Mount) bool {
	store, _ := m.Name.(string)
	return store == "" && (m.Type == deploykit.VolumeBackingBind || m.Type == deploykit.VolumeBackingNamed)
}

// storePlacements splits the flag placements: a placement of a mount that names a store (per
// stores, the deployment's mount map over its box's `default:`) becomes that store's node, and
// the returned placements carry the name alone under those keys.
func storePlacements(placements, stores map[string]spec.Mount) (rest, nodes map[string]spec.Mount, keys []string, err error) {
	rest, nodes = maps.Clone(placements), map[string]spec.Mount{}
	for _, key := range slices.Sorted(maps.Keys(placements)) {
		flag := placements[key]
		store, _ := stores[key].Name.(string)
		if store == "" || !placesStore(flag) {
			continue
		}
		if prior, ok := nodes[store]; ok && (prior.Type != flag.Type || prior.Host != flag.Host) {
			return nil, nil, nil, fmt.Errorf("mount %q: the store %q is placed twice with different backings", key, store)
		}
		nodes[store], rest[key] = flag, spec.Mount{Name: store}
		keys = append(keys, key)
	}
	return rest, nodes, keys, nil
}

// placeNamedStores writes the node of every store a flag places and returns the placements the
// deployment keeps, with the keys whose store it placed. A mount names its store in the
// deployment's mount map, or in its box's `default:`.
func placeNamedStores(ctx context.Context, ex *sdk.Executor, project *spec.UnifiedFile, c *spec.PodConfigSetupRequest, box string, placements map[string]spec.Mount) (map[string]spec.Mount, []string, error) {
	if !slices.ContainsFunc(slices.Collect(maps.Values(placements)), placesStore) {
		return placements, nil, nil
	}
	stores, err := defaultStoreMounts(ctx, ex, project, c.Box, box)
	if err != nil {
		return nil, nil, err
	}
	mounts, err := loadProjectMounts(ctx, ex, c.Box, c.Instance)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving the project-declared mount map: %w", err)
	}
	rest, nodes, keys, err := storePlacements(placements, layerMountPlacements(stores, mounts))
	if err != nil {
		return nil, nil, err
	}
	if err := writeStoreNodes(ctx, nodes); err != nil {
		return nil, nil, fmt.Errorf("placing the named stores: %w", err)
	}
	return rest, keys, nil
}

// writeStoreNodes writes each placed store's `volume` node into the local document: `type` and
// `host` are replaced, and every other field of a node already there is kept.
func writeStoreNodes(ctx context.Context, nodes map[string]spec.Mount) error {
	if len(nodes) == 0 {
		return nil
	}
	path, err := kit.DefaultDeployConfigPath(ctx)
	if err != nil {
		return fmt.Errorf("locate the local document: %w", err)
	}
	return perhost.Apply(path, func(root *yaml.Node) (bool, error) {
		for _, name := range slices.Sorted(maps.Keys(nodes)) {
			if err := setVolumeNode(root, name, nodes[name]); err != nil {
				return false, err
			}
		}
		return true, nil
	})
}

// setVolumeNode sets the backing of the top-level `volume` node called name, writing the node when
// the document holds none. A name the document gives another kind of node is refused.
func setVolumeNode(root *yaml.Node, name string, m spec.Mount) error {
	node := yamlValue(root, name)
	if node == nil {
		body := &yaml.Node{Kind: yaml.MappingNode}
		setYAML(body, "description", "The shared store "+name)
		node = &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Value: "volume"}, body}}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, node)
	}
	body := yamlValue(node, "volume")
	if body == nil || body.Kind != yaml.MappingNode {
		return fmt.Errorf("the local document's %q is not a volume node, so the store %q cannot be placed", name, name)
	}
	setYAML(body, "type", m.Type)
	setYAML(body, "host", string(m.Host))
	return nil
}

// yamlValue is the value of key in a mapping node, nil when it has none.
func yamlValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; m != nil && i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// setYAML sets key to the string value in a mapping node; an empty value removes the key.
func setYAML(m *yaml.Node, key, value string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value != key {
			continue
		}
		if value == "" {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
		m.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Value: value}
		return
	}
	if value != "" {
		m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, &yaml.Node{Kind: yaml.ScalarNode, Value: value})
	}
}
