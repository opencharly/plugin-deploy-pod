package deploypod

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"strings"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// mountNamePattern is `#Name`: the kebab-case spelling of a name the user chooses (D-NAME-2). A
// mount's key is such a name, so a placement naming anything else is refused where it is parsed.
var mountNamePattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// mountPlacementEnvVar is the environment variable that carries a box's placements when no flag
// does: `CHARLY_VOLUMES_<BOX>` with the box name upper-cased and `-` spelled `_`.
func mountPlacementEnvVar(box string) string {
	return "CHARLY_VOLUMES_" + strings.ToUpper(strings.ReplaceAll(box, "-", "_"))
}

// mountPlacements parses the placement flags and the box's environment variable into the
// command-line layer of the deployment's `mount:` map (DESIGN §14.5: the flag and environment
// override is the most specific step). Each entry is `name[:type[:host]]` (`--volume`, the
// variable), `name[=host]` (`--bind`, a bind placement) or `name` (`--encrypt`, an encrypted
// placement). The first placement of a name wins; the variable is read only when no flag places
// anything. The result is nil when nothing places a volume.
func mountPlacements(volumeFlag, bind, encrypt []string, box string) (map[string]spec.Mount, error) {
	out := map[string]spec.Mount{}
	add := func(name string, m spec.Mount) error {
		if !mountNamePattern.MatchString(name) {
			return fmt.Errorf("placement %q: a mount name is kebab-case (a-z, 0-9, single hyphens)", name)
		}
		if _, seen := out[name]; !seen {
			out[name] = m
		}
		return nil
	}
	for _, v := range volumeFlag {
		name, m, err := parseMountPlacement(v)
		if err != nil {
			return nil, err
		}
		if err := add(name, m); err != nil {
			return nil, err
		}
	}
	for _, b := range bind {
		name, host, _ := strings.Cut(b, "=")
		if err := add(name, spec.Mount{Type: deploykit.VolumeBackingBind, Host: spec.HostPath(host)}); err != nil {
			return nil, err
		}
	}
	for _, e := range encrypt {
		if err := add(e, spec.Mount{Type: deploykit.VolumeBackingEncrypted}); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		for entry := range strings.SplitSeq(os.Getenv(mountPlacementEnvVar(box)), ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			name, m, err := parseMountPlacement(entry)
			if err != nil {
				return nil, err
			}
			if err := add(name, m); err != nil {
				return nil, err
			}
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// parseMountPlacement reads one `name[:type[:host]]` placement. The type is `bind`, `volume` or
// `encrypted` (`encrypt` is its short spelling); a placement that names none leaves it unwritten, so
// the schema default (deploykit.DefaultVolumeBacking) applies. Any other word is refused here, with
// the words the engine accepts, rather than reaching the mount resolver.
func parseMountPlacement(entry string) (string, spec.Mount, error) {
	parts := strings.SplitN(entry, ":", 3)
	m := spec.Mount{}
	if len(parts) >= 2 && parts[1] != "" {
		m.Type = parts[1]
	}
	if m.Type == "encrypt" {
		m.Type = deploykit.VolumeBackingEncrypted
	}
	switch m.Type {
	case "", deploykit.VolumeBackingNamed, deploykit.VolumeBackingBind, deploykit.VolumeBackingEncrypted:
	default:
		return "", spec.Mount{}, fmt.Errorf("placement %q: type %q is not one of volume, bind, encrypted", entry, m.Type)
	}
	if len(parts) == 3 {
		m.Host = spec.HostPath(parts[2])
	}
	return parts[0], m, nil
}

// layerMountPlacements layers the command-line placements over the deployment's mount map per
// key, through the one overlay merge (deploykit.MergeDeployNode), and returns a new map. A nil
// layer returns the map unchanged.
func layerMountPlacements(mounts, layer map[string]spec.Mount) map[string]spec.Mount {
	if len(layer) == 0 {
		return mounts
	}
	return deploykit.MergeDeployNode(spec.DeployNode{Mount: mounts}, spec.DeployNode{Mount: layer}).Mount
}

// persistedPlacements is the per-host entry's `mount:` after this run: what earlier runs
// persisted, with this run's placements layered over it per key. A key in replaced loses its prior
// entry, so a mount whose store a flag placed keeps the name alone. It is nil when the run places
// nothing, which leaves the entry's `mount:` untouched.
func persistedPlacements(dc *deploykit.DeployConfig, box, instance string, placements map[string]spec.Mount, replaced []string) map[string]spec.Mount {
	if len(placements) == 0 {
		return nil
	}
	var prior map[string]spec.Mount
	if dc != nil {
		if node, ok := dc.Lookup(box, instance); ok {
			prior = maps.Clone(node.Mount)
		}
	}
	for _, key := range replaced {
		delete(prior, key)
	}
	return layerMountPlacements(prior, placements)
}
