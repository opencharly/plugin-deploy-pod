package deploypod

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// configProject is the project `config` reads a deployment's defaults and box from. Without it a
// volume would miss its default store and the box chain its mount points, so a project that does
// not load fails `config` before it writes anything.
func configProject(ctx context.Context, ex *sdk.Executor, box string) (*spec.UnifiedFile, bool, error) {
	uf, ok, err := loadProjectUnified(ctx, ex, box)
	if err != nil {
		return nil, false, fmt.Errorf("loading the project for deploy %q: %w", box, err)
	}
	return uf, ok, nil
}

// defaultStoreMounts is the named `mount:` entries the box's and candies' `default:` give a
// deployment (D-DEF-3). Core's linker resolves them, not this plugin: it loads a document that
// imports the project and holds one deployment of the box, and the named stores of that resolved
// node are what `config` records. A box the project does not hold has no `default:` to read.
func defaultStoreMounts(ctx context.Context, ex *sdk.Executor, project *spec.UnifiedFile, key, box string) (map[string]spec.Mount, error) {
	if !projectHoldsBox(project, box) {
		return nil, nil
	}
	dir, err := projectDirFor(ctx, ex, key)
	if err != nil {
		return nil, fmt.Errorf("resolve the project dir for %q: %w", key, err)
	}
	tmp, err := os.MkdirTemp("", "charly-box-defaults-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	doc := fmt.Sprintf("import:\n    - project: %q\nprobe:\n    pod:\n        image: project.%s\n", filepath.Join(dir, spec.UnifiedFileName), box)
	if err := os.WriteFile(filepath.Join(tmp, spec.UnifiedFileName), []byte(doc), 0o600); err != nil {
		return nil, err
	}
	linked, ok, err := loadUnifiedForBox(ctx, ex, tmp)
	if err != nil {
		return nil, fmt.Errorf("resolving the default: of box %q: %w", box, err)
	}
	if !ok || linked == nil {
		return nil, fmt.Errorf("resolving the default: of box %q: the loader returned no project", box)
	}
	named := map[string]spec.Mount{}
	for name, m := range linked.Deploy["probe"].Mount {
		if store, _ := m.Name.(string); store != "" {
			named[name] = m
		}
	}
	return named, nil
}

// storeBox is the box whose `default:` the deployment takes: the reference it resolved when the
// project holds it, otherwise the box the image records it was built from. An instance's reference
// comes from its base entry's image, which names no project box.
func storeBox(project *spec.UnifiedFile, ref, imageBox string) string {
	if projectHoldsBox(project, ref) {
		return ref
	}
	return imageBox
}

// projectHoldsBox reports whether box, a bare or namespace-qualified name, is a box of the project.
func projectHoldsBox(project *spec.UnifiedFile, box string) bool {
	for project != nil {
		if _, ok := project.Box[box]; ok {
			return true
		}
		head, rest, dotted := strings.Cut(box, ".")
		if !dotted {
			return false
		}
		project, box = project.Namespaces[head], rest
	}
	return false
}

// withDefaultStores adds each default store the command line does not place itself.
func withDefaultStores(placements, defaults map[string]spec.Mount) map[string]spec.Mount {
	for name, m := range defaults {
		if _, placed := placements[name]; placed {
			continue
		}
		if placements == nil {
			placements = map[string]spec.Mount{}
		}
		placements[name] = m
	}
	return placements
}

// unstoredVolumes is the box's volumes that the local entry places nowhere and that hold nothing
// yet, neither as an engine volume nor as the deployment's own directory: the ones a default store
// can take without moving anything a deployment wrote. An entry `{}` places nothing (it is the
// schema's own default, which mounts every declared mount point).
func unstoredVolumes(ctx context.Context, venue venueExecutor, engine, dataHome string, meta *spec.BoxMetadata, box, instance string, entry spec.DeployNode) (map[string]bool, error) {
	volumes, _, err := resolveDeployVolumeBacking(meta.Box, box, instance, meta.Volume, nil, "", "")
	if err != nil || len(volumes) == 0 {
		return nil, err
	}
	listed, err := venue.VenueCapture(ctx, shellJoin([]string{kit.EngineBinary(engine), "volume", "ls", "--format", "{{.Name}}"}))
	if err != nil {
		return nil, fmt.Errorf("listing the engine's volumes: %w", err)
	}
	existing := map[string]bool{}
	for _, name := range strings.Fields(listed) {
		existing[name] = true
	}
	placed := map[string]bool{}
	for name, m := range entry.Mount {
		if store, _ := m.Name.(string); store != "" || m.Type != "" || m.Host != "" || m.Path != "" || m.Writable != nil {
			placed[name] = true
		}
	}
	for _, v := range entry.Volume {
		placed[v.Name] = true
	}
	unstored := map[string]bool{}
	for _, v := range volumes {
		key := strings.TrimPrefix(v.VolumeName, deploykit.DeployVolumePrefix(box, instance))
		_, err := os.Stat(filepath.Join(dataHome, "volume", deploykit.DeploymentVolumeIdentity(box, instance)+"--"+key))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("volume %q: %w", key, err)
		}
		if !existing[v.VolumeName] && errors.Is(err, fs.ErrNotExist) && !placed[key] {
			unstored[key] = true
		}
	}
	return unstored, nil
}

// projectDeclares reports whether the project authors this deployment, whose resolved node then
// carries its defaults already. The match is exact, as the mount map's own lookup is.
func projectDeclares(project *spec.UnifiedFile, box, instance string) bool {
	if project == nil {
		return false
	}
	_, ok := project.Deploy[spec.DeployKey(box, instance)]
	return ok
}
