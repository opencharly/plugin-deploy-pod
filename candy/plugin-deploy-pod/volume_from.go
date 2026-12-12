package deploypod

// volume_from.go — a volume node's `from:` (D-VOL-7): what an empty volume starts as. It names
// another volume node, whose storage is cloned, or a box, whose content at the mount's guest path
// is copied. The copy itself is deploykit.FillVolume.

import (
	"fmt"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// fillVolume is the sdk's one volume fill; a package variable so a test can record the call.
var fillVolume = deploykit.FillVolume

// localBoxImage is the newest locally built image of a box and its metadata.
func localBoxImage(engine string) func(box string) (string, *spec.BoxMetadata, error) {
	return func(box string) (string, *spec.BoxMetadata, error) {
		ref, err := kit.ResolveNewestLocalCalVer(engine, box)
		if err != nil {
			return "", nil, err
		}
		meta, err := deploykit.ExtractMetadata(engine, ref)
		if err != nil {
			return "", nil, err
		}
		if meta == nil {
			return "", nil, fmt.Errorf("image %s carries no box metadata", ref)
		}
		return ref, meta, nil
	}
}

// fromFill is the fill a volume node's `from:` asks for, at the mount's guest path. The volume it
// fills is set by the caller.
func (rc mountResolveContext) fromFill(from, target string) (*deploykit.VolumeFill, error) {
	if rc.Seed == nil {
		return nil, fmt.Errorf("from: %q: no box image to run the copy with", from)
	}
	fill := &deploykit.VolumeFill{Engine: rc.Seed.Engine, ImageRef: rc.Seed.ImageRef, Meta: rc.Seed.Meta}
	if node, ok := rc.Volumes[from]; ok {
		source, err := rc.nodeSource(from, node)
		if err != nil {
			return nil, fmt.Errorf("from: %q: %w", from, err)
		}
		fill.SourceVolume = source
		return fill, nil
	}
	ref, meta, err := rc.BoxImage(from)
	if err != nil {
		return nil, fmt.Errorf("from: %q names no volume node and no locally built box (a source is not supported): %w", from, err)
	}
	fill.ImageRef, fill.Meta, fill.BoxPath = ref, meta, target
	return fill, nil
}

// nodeSource is the `-v` source of a volume node's own storage.
func (rc mountResolveContext) nodeSource(name string, node spec.VolumeFields) (string, error) {
	if node.Type == deploykit.VolumeBackingEncrypted {
		return "", fmt.Errorf("an encrypted volume cannot be cloned: its plaintext is not mounted here")
	}
	mount := spec.Mount{Name: name, Type: node.Type, Host: node.Host}
	realName, err := deploykit.RealizedVolumeName(rc.DeploymentIdentity, name, mount)
	if err != nil {
		return "", err
	}
	storage, err := deploykit.VolumeStorageFor(realName, rc.DataHome, rc.RuntimeDir)
	if err != nil {
		return "", err
	}
	backing := node.Type
	if backing == "" {
		backing = deploykit.DefaultVolumeBacking
	}
	return mountSource(mount, storage, backing)
}

// seedEngine is the engine that runs a box's copy, empty when there is no box.
func seedEngine(seed *boxSeed) string {
	if seed == nil {
		return ""
	}
	return seed.Engine
}
