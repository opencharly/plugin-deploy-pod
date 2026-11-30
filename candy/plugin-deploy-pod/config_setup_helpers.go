package deploypod

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/spec/spec"
	"github.com/opencharly/spec/storeroot"
)

// config_setup_helpers.go — pure (no host/loader/registry coupling) helpers ported VERBATIM from
// the former charly-core config_image.go, alongside the small "one seam bundles several pure
// calls" plugin-local glue (secretDepNames, secretResolution).

// resolveHostCharlyBin decodes the HOST-resolved charly binary path from the caller's
// host_env_json (spec.HostEnv, populated by the host's core hostEnvJSON() helper, threaded as
// DATA on the OpRun dispatch envelope — candy/plugin-pod forwards it into the request; the former
// hostBuildPodConfigSetup forwarder is DELETED, K-wave 2 cone R3). NEVER call os.Executable()
// here instead: from inside this out-of-process plugin that resolves to the PLUGIN's OWN binary
// path, not the charly CLI — the exact defect the R10 bed-found bug on
// #DeployTargetDispatchRequest.host_env_json already documents for the lifecycle-Op family,
// which Setup's quadlet emission (deploykit.QuadletConfig.CharlyBin, the encrypted-mount
// ExecStartPre line) shared until now. Falls back to os.Executable() only as a last resort (an
// old core build that predates the host_env_json wiring) so a missing seam degrades to the
// pre-fix behavior rather than an empty path.
func resolveHostCharlyBin(hostEnvJSON []byte) string {
	if len(hostEnvJSON) > 0 {
		var env spec.HostEnv
		if err := json.Unmarshal(hostEnvJSON, &env); err == nil && env.CharlyBin != "" {
			return env.CharlyBin
		}
	}
	bin, _ := os.Executable()
	return bin
}

// secretDepNames is the slice-returning sibling of secretDeclaredOnBox in secret_migration.go
// (the credential-backed env var names an image declares via secret_accepts/secret_requires).
func secretDepNames(meta *spec.BoxMetadata) []string {
	if meta == nil || (len(meta.SecretRequire) == 0 && len(meta.SecretAccept) == 0) {
		return nil
	}
	names := make([]string, 0, len(meta.SecretRequire)+len(meta.SecretAccept))
	for _, dep := range meta.SecretRequire {
		names = append(names, dep.Name)
	}
	for _, dep := range meta.SecretAccept {
		names = append(names, dep.Name)
	}
	return names
}

// secretResolution is the plugin's JSON-boundary type for #PodConfigProvisionSecretsReply's
// ResolutionsJSON (default Go json tags — Name/Source/Resolved/Required) so it round-trips
// without a shared CUE type (a small, stable, JSON-only boundary).
type secretResolution struct {
	Name     string
	Source   string
	Resolved bool
	Required bool
}

// checkMissingEnvRequires mirrors charly-core's function of the same name.
func checkMissingEnvRequires(boxName string, requires []spec.EnvDependency, resolvedEnv []string) error {
	resolved := make(map[string]bool, len(resolvedEnv))
	for _, e := range resolvedEnv {
		if k, _, ok := strings.Cut(e, "="); ok {
			resolved[k] = true
		}
	}
	var missing []spec.EnvDependency
	for _, dep := range requires {
		if !resolved[dep.Name] {
			missing = append(missing, dep)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	fmt.Fprintf(os.Stderr, "\nError: %s requires the following environment variable(s):\n\n", boxName)
	for _, dep := range missing {
		desc := ""
		if dep.Description != "" {
			desc = " — " + dep.Description
		}
		fmt.Fprintf(os.Stderr, "  %s%s\n", dep.Name, desc)
	}
	fmt.Fprintf(os.Stderr, "\nSet them with -e flags, --env-file, or charly.yml env:\n\n")
	fmt.Fprintf(os.Stderr, "  charly config %s", boxName)
	for _, dep := range missing {
		fmt.Fprintf(os.Stderr, " -e %s=...", dep.Name)
	}
	fmt.Fprintf(os.Stderr, "\n\n")
	return fmt.Errorf("missing required environment variable(s) for %s", boxName)
}

// checkMissingSecretRequires reports the required credential-backed secrets this deploy could not
// resolve, and classifies the failure before advising a remedy.
func checkMissingSecretRequires(boxName string, requires []spec.EnvDependency, resolutions []secretResolution) error {
	report, err := missingSecretReport(boxName, requires, resolutions)
	if report != "" {
		fmt.Fprint(os.Stderr, report)
	}
	return err
}

// missingSecretReport is the pure body of checkMissingSecretRequires: it returns the operator-facing
// report and the error, and decides which of two VERY different failures the deploy hit.
//
// The resolution carries the resolver's SOURCE (`keyring` | `config` | `env` | `locked` |
// `unavailable` | `default`), and this function used to discard it — so an unreadable store
// ("locked", "unavailable") rendered exactly like an absent credential, and the operator was told to
// store a value they already had, at the default coordinate, duplicating it
// (opencharly/plugin-deploy-pod#61, reported from the field as opencharly/sdk#526). Every missing
// entry now names the coordinate it was looked up at — the same `deploykit.SecretKeyForDep` split the resolver
// uses, so the report cannot disagree with the query — and an unreadable store produces its own
// message and its own error.
func missingSecretReport(boxName string, requires []spec.EnvDependency, resolutions []secretResolution) (string, error) {
	resolvedByName := make(map[string]bool, len(resolutions))
	sourceByName := make(map[string]string, len(resolutions))
	for _, r := range resolutions {
		if r.Resolved {
			resolvedByName[r.Name] = true
			continue
		}
		sourceByName[r.Name] = r.Source
	}

	var missing, unreadable []spec.EnvDependency
	for _, dep := range requires {
		if resolvedByName[dep.Name] {
			continue
		}
		if secretSourceUnreadable(sourceByName[dep.Name]) {
			unreadable = append(unreadable, dep)
			continue
		}
		missing = append(missing, dep)
	}
	if len(missing) == 0 && len(unreadable) == 0 {
		return "", nil
	}

	var b strings.Builder
	if len(unreadable) > 0 {
		fmt.Fprintf(&b, "\nError: %s could not READ the credential store for:\n\n", boxName)
		for _, dep := range unreadable {
			service, key := deploykit.SecretKeyForDep(dep)
			fmt.Fprintf(&b, "  %-34s %s/%s (source: %s)\n", dep.Name, service, key, sourceByName[dep.Name])
		}
		fmt.Fprintf(&b, "\nThe value may well be stored — an unreadable store is NOT an absent credential.\n")
		fmt.Fprintf(&b, "  locked:      unlock your keyring, then re-run this command\n")
		fmt.Fprintf(&b, "  unavailable: start a Secret Service provider, or pin `charly settings set secret_backend config`\n")
		fmt.Fprintf(&b, "To confirm the value yourself: charly secrets get %s\n\n", secretCoordinateHint(unreadable[0]))
	}
	if len(missing) > 0 {
		fmt.Fprintf(&b, "\nError: %s requires the following credential-backed secret(s):\n\n", boxName)
		for _, dep := range missing {
			service, key := deploykit.SecretKeyForDep(dep)
			desc := ""
			if dep.Description != "" {
				desc = " — " + dep.Description
			}
			fmt.Fprintf(&b, "  %-34s %s/%s%s\n", dep.Name, service, key, desc)
		}
		fmt.Fprintf(&b, "\nStore them in the credential backend, or pass -e once to auto-import:\n\n")
		fmt.Fprintf(&b, "  charly config %s", boxName)
		for _, dep := range missing {
			fmt.Fprintf(&b, " -e %s=...", dep.Name)
		}
		fmt.Fprintf(&b, "\n\n")
	}

	if len(unreadable) > 0 {
		return b.String(), fmt.Errorf("could not read the credential store for %d required secret(s) on %s", len(unreadable), boxName)
	}
	return b.String(), fmt.Errorf("missing required credential-backed secret(s) for %s", boxName)
}

// secretSourceUnreadable reports whether a resolution's SOURCE means the STORE could not be read, as
// opposed to "the store was read and this coordinate is empty". Only the two unreadable sources
// suppress the store-it advice.
func secretSourceUnreadable(source string) bool {
	return source == "locked" || source == "unavailable"
}

// secretCoordinateHint renders a dependency's store identity as `service key` for a copy-pasteable
// `charly secrets get` — the same split `deploykit.SecretKeyForDep` gives the resolver.
func secretCoordinateHint(dep spec.EnvDependency) string {
	service, key := deploykit.SecretKeyForDep(dep)
	return service + " " + key
}

// warnMissingMCPRequires mirrors charly-core's function of the same name.
func warnMissingMCPRequires(boxName string, requires []spec.EnvDependency, mcpServers []spec.MCPProvideEntry) {
	resolved := make(map[string]bool, len(mcpServers))
	for _, s := range mcpServers {
		resolved[s.Name] = true
	}
	for _, dep := range requires {
		if !resolved[dep.Name] {
			desc := dep.Description
			if desc != "" {
				desc = " (" + desc + ")"
			}
			fmt.Fprintf(os.Stderr, "Warning: %s requires MCP server %s%s — not available\n", boxName, dep.Name, desc)
		}
	}
}

// parseVolumeFlags mirrors the former BoxConfigSetupCmd.parseVolumeFlags.
func parseVolumeFlags(c *spec.PodConfigSetupRequest) []spec.DeployVolume {
	var configs []spec.DeployVolume
	seen := make(map[string]bool)
	for _, v := range c.VolumeFlag {
		parts := strings.SplitN(v, ":", 3)
		dv := spec.DeployVolume{Name: parts[0]}
		if len(parts) >= 2 {
			dv.Type = parts[1]
		}
		if len(parts) >= 3 {
			dv.Host = parts[2]
		}
		if dv.Type == "" {
			dv.Type = "volume"
		}
		if dv.Type == "encrypt" {
			dv.Type = "encrypted"
		}
		if !seen[dv.Name] {
			configs = append(configs, dv)
			seen[dv.Name] = true
		}
	}
	for _, b := range c.Bind {
		if seen[b] || seen[strings.SplitN(b, "=", 2)[0]] {
			continue
		}
		if before, after, ok := strings.Cut(b, "="); ok {
			configs = append(configs, spec.DeployVolume{Name: before, Type: "bind", Host: after})
			seen[before] = true
		} else {
			configs = append(configs, spec.DeployVolume{Name: b, Type: "bind"})
			seen[b] = true
		}
	}
	for _, e := range c.Encrypt {
		if !seen[e] {
			configs = append(configs, spec.DeployVolume{Name: e, Type: "encrypted"})
			seen[e] = true
		}
	}
	return configs
}

// parseVolumeEnv mirrors the former charly-core function of the same name — pure env-var read.
func parseVolumeEnv(boxName string) []spec.DeployVolume {
	envVarName := "CHARLY_VOLUMES_" + strings.ToUpper(strings.ReplaceAll(boxName, "-", "_"))
	envVal := os.Getenv(envVarName)
	if envVal == "" {
		return nil
	}
	var configs []spec.DeployVolume
	for entry := range strings.SplitSeq(envVal, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, ":", 3)
		dv := spec.DeployVolume{Name: parts[0]}
		if len(parts) >= 2 {
			dv.Type = parts[1]
		}
		if len(parts) >= 3 {
			dv.Host = parts[2]
		}
		if dv.Type == "" {
			dv.Type = "volume"
		}
		if dv.Type == "encrypt" {
			dv.Type = "encrypted"
		}
		configs = append(configs, dv)
	}
	return configs
}

// persistResourceCaps mirrors the former BoxConfigSetupCmd.persistResourceCaps: mutates the
// (already plugin-loaded) dc in place and re-saves it via the save-deploy seam iff any resource
// flag was set.
func persistResourceCaps(ctx context.Context, ex *sdk.Executor, dc **deploykit.DeployConfig, c *spec.PodConfigSetupRequest) error {
	if c.MemoryMax == "" && c.MemoryHigh == "" && c.MemorySwapMax == "" && c.Cpus == "" {
		return nil
	}
	key := spec.DeployKey(c.Box, c.Instance)
	fresh, err := mutateDeploy(ctx, ex, "charly config resource-caps", func(d *deploykit.DeployConfig) (bool, error) {
		entry := d.Deploy[key]
		if entry.Security == nil {
			entry.Security = &spec.SecurityConfig{}
		}
		if c.MemoryMax != "" {
			entry.Security.MemoryMax = c.MemoryMax
		}
		if c.MemoryHigh != "" {
			entry.Security.MemoryHigh = c.MemoryHigh
		}
		if c.MemorySwapMax != "" {
			entry.Security.MemorySwapMax = c.MemorySwapMax
		}
		if c.Cpus != "" {
			entry.Security.Cpus = c.Cpus
		}
		d.Deploy[key] = entry
		return true, nil
	})
	if err != nil {
		return err
	}
	*dc = fresh
	return nil
}

// resolveDeployPorts self-heals a nil/absent overlay (dc / dc.Deploy) exactly like
// persistResourceCaps above, then resolves and persists this deploy's ports via
// kit.ResolveDeployPorts. Extracted from runConfig (config_setup.go) for direct unit testing —
// task #19's regression: the pre-fix code guarded this block on `dc != nil && dc.Deploy != nil`
// and SKIPPED port resolution entirely whenever no per-host overlay existed yet, which is exactly
// the state of a fresh disposable check bed's XDG-isolated environment on its first-ever `charly
// config`. With resolution skipped, meta.Port kept the image label's bare container ports, which
// quadlet rendering (LocalizePort -> spec.ParsePortMapping's bare-number case) then treats as a
// literal host==container 1:1 publish — so every deploy sharing a container port (all nine
// check-pod-derived beds share container port 18794) collided on the identical literal host port
// on their first config, contradicting the documented contract
// (plugins/core/skills/deploy/SKILL.md "Auto port mapping": port resolution runs
// unconditionally at `charly config`, auto-allocating a free host port per inherited container
// port unless pinned). Self-healing dc/dc.Deploy here — instead of skipping — makes port
// resolution (and, as a side effect, every other per-deploy overlay merge downstream in
// MergeDeployOntoMetadata, which shares the same dc.Deploy-nil guard) run correctly on a bed's
// very first config, matching every subsequent config/update.
// ensureDeployEntryImage writes the resolved image onto a deploy entry that carries none, in its
// own locked mutation, BEFORE any other per-deploy overlay writer runs.
//
// `image:` is mandatory on a pod deploy, and deploykit.SaveDeployConfig's degraded-load guard
// refuses to write a file that holds an entry the loader cannot read. On a first-time
// `charly config` every writer in this run creates the entry from nothing — ports, then resource
// caps, then project-declared volumes — so without this the first writer leaves an unloadable
// entry (`resolved_port:` with no `image:`) and the next one fails with "N deploy entr(y|ies) but
// only M load"; every retry recreates it. The deploy can never be configured
// (opencharly/plugin-deploy-pod#93). It also heals an entry an older run left partial.
//
// A no-op when the entry already carries its image (returns false from the mutation, so nothing is
// written).
func ensureDeployEntryImage(ctx context.Context, ex *sdk.Executor, dc **deploykit.DeployConfig, key, image string) error {
	if image == "" {
		return nil
	}
	fresh, err := mutateDeploy(ctx, ex, "charly config deploy-entry-image", func(d *deploykit.DeployConfig) (bool, error) {
		entry := d.Deploy[key]
		if entry.Image != "" {
			return false, nil
		}
		entry.Image = image
		d.Deploy[key] = entry
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("writing the deploy entry's image: %w", err)
	}
	*dc = fresh
	return nil
}

func resolveDeployPorts(ctx context.Context, ex *sdk.Executor, dc **deploykit.DeployConfig, key string, meta *spec.BoxMetadata, cliPins ...string) error {
	containerPorts := kit.ContainerPortsFromMappings(meta.Port)
	var resolved []string
	// The ALLOCATION runs inside the locked cycle, against a freshly-read overlay — not just the
	// write. kit.ResolveDeployPorts picks free host ports against OccupiedHostPorts(dc, key), so
	// resolving against the caller's minutes-old snapshot would hand two concurrently-configuring
	// beds the same host port even though the file write itself is serialized.
	fresh, err := mutateDeploy(ctx, ex, "charly config resolve-ports", func(d *deploykit.DeployConfig) (bool, error) {
		overlay := d.Deploy[key]
		// The operator's own `-p` pins are part of the resolver's INPUT, not only of the
		// post-resolution override merge: this resolution runs BEFORE config_setup.go applies
		// c.Port, and the quadlet publishes ResolvedPort — so on a deploy's FIRST config a pin
		// would otherwise be replaced by an auto-allocation, be accepted, printed, and silently
		// dropped (plugin-deploy-pod#52). CLI pins go LAST so they win over an authored entry
		// pin, matching kit.ApplyPortOverrides' precedence.
		pins := append(append([]string{}, overlay.Port...), cliPins...)
		if len(containerPorts) == 0 && len(pins) == 0 {
			return false, nil
		}
		picked, rErr := kit.ResolveDeployPorts(containerPorts, pins, overlay.ResolvedPort, deploykit.OccupiedHostPorts(d, key))
		if rErr != nil {
			return false, fmt.Errorf("resolving deploy ports: %w", rErr)
		}
		if kit.SameStringSlice(overlay.ResolvedPort, picked) {
			return false, nil
		}
		overlay.ResolvedPort = picked
		d.Deploy[key] = overlay
		resolved = picked
		return true, nil
	})
	if err != nil {
		return err
	}
	*dc = fresh
	if len(resolved) > 0 {
		fmt.Fprintf(os.Stderr, "Resolved ports for %s: %s\n", key, strings.Join(resolved, ", "))
	}
	return nil
}

// loadProjectVolume resolves the deploy's PROJECT-declared `volume:` override — the entity as
// authored in the PROJECT's own charly.yml (e.g. a disposable check bed's `volume: [{name:
// enc-data, type: encrypted}]`) — which the per-host overlay `loadDeploy` reads (LoadDeployConfig,
// ~/.config/charly/charly.yml) never carries on its own. Resolved PLUGIN-SIDE (#55 Cone A Unit 3a):
// the former "pod-config-project-volume" host seam (which re-loaded the merged tree via the core
// the former host merged-tree read) is DELETED — this reads the SAME merged project+operator tree itself via
// loaderkit.ResolveMergedTreeViaExecutor (the plugin-safe merged-tree resolver), keyed by
// DeployKey exactly as the seam did. dir comes from the "deploy-plugins-connect" seam (the
// authoritative host project dir + the kind-plugin connect the loader needs). Returns (nil, nil)
// when the project declares no override for this deploy (or there is no project — labels-only).
// loadProjectVolume is a package var (not a plain func) so resolveDeployVolumes' precedence tests
// can stub the project-consult leg directly — the loader-over-executor path it now drives cannot be
// mocked through a single HostBuild-kind stub the way the former one-shot seam could.
var loadProjectVolume = func(ctx context.Context, ex *sdk.Executor, box, instance string) ([]spec.DeployVolume, error) {
	var pre spec.DeployPluginsConnectReply
	if err := hostBuild(ctx, ex, deployPluginsConnectKind, spec.DeployPluginsConnectRequest{Path: box}, &pre); err != nil || pre.Dir == "" {
		return nil, nil
	}
	tree, err := loaderkit.ResolveMergedTreeViaExecutor(ctx, ex, pre.Dir)
	if err != nil {
		return nil, err
	}
	node, ok := tree[spec.DeployKey(box, instance)]
	if !ok || len(node.Volume) == 0 {
		return nil, nil
	}
	return node.Volume, nil
}

// persistDeployVolumes mirrors persistResourceCaps' Security-write shape for Volume: seeds the
// per-host overlay entry's Volume field with a project-declared volume override, exactly as a
// --volume flag would, so the declaration takes effect on every subsequent read (charly config
// status, the enc mount/unmount plan, …) without re-resolving the project each time. Also stamps
// VolumeProjectChecked=true — the project consult happened THIS call, regardless of outcome — so
// resolveDeployVolumes never repeats it (see that function's doc for why this bit must be
// distinct from "the overlay entry exists").
func persistDeployVolumes(ctx context.Context, ex *sdk.Executor, dc **deploykit.DeployConfig, c *spec.PodConfigSetupRequest, volumes []spec.DeployVolume) error {
	key := spec.DeployKey(c.Box, c.Instance)
	fresh, err := mutateDeploy(ctx, ex, "charly config persist-volumes", func(d *deploykit.DeployConfig) (bool, error) {
		entry := d.Deploy[key]
		entry.Volume = volumes
		entry.VolumeProjectChecked = true
		d.Deploy[key] = entry
		return true, nil
	})
	if err != nil {
		return err
	}
	*dc = fresh
	return nil
}

// resolveDeployVolumes computes the deployVolumes list Setup applies for this run, in priority
// order: CLI --volume/--bind/--encrypt flags > the CHARLY_VOLUMES_<BOX> env var > the per-host
// overlay's existing Volume entry > the deploy's PROJECT-declared `volume:` override (a hit on
// this LAST fallback is persisted into the overlay via persistDeployVolumes, exactly as a
// --volume flag would, so the declaration takes effect and every subsequent read resolves it
// without re-consulting the project). This is the exact fallback chain the volume-persistence gap
// left incomplete: a project-declared deploy-level `volume:` (e.g. a disposable check bed's
// `volume: [{type: encrypted}]` in box/<distro>/charly.yml) previously reached NONE of these — CLI
// flags, env, and the overlay were all silent on it — so it was silently dropped and the encrypted
// bind mount was never established (the check-enc-pod R10 regression). dc is a pointer-to-pointer
// so a project-declared hit can seed a previously-nil overlay, mirroring persistResourceCaps.
//
// The project fallback fires ONLY when overlay.VolumeProjectChecked is NOT yet set for this
// deploy key — an explicit "the project has already been consulted once" bit, NEVER a proxy
// like overlay-key EXISTENCE or `len(overlay.Volume) == 0`. Both those proxies are ambiguous:
// the SAME per-host overlay entry is ALSO written by unrelated Setup stages before
// resolveDeployVolumes ever runs (the port-resolution block in config_setup.go creates the key
// with a resolved ResolvedPort the moment a deploy has ANY container port, and
// persistResourceCaps writes it when a memory/cpu flag is set) — so "the key exists with an
// empty Volume" is produced by BOTH "an unrelated write already happened" (project never
// consulted; a project-declared volume on a PORTED deploy would be silently dropped on its
// FIRST config — the round-3 BLOCKING regression this fix closes, RCA'd 2026-07-24) AND
// "the project WAS consulted and genuinely declares nothing" (re-querying it every subsequent
// `charly config`/`charly update` is the round-2 regression this fix ALSO must keep closed).
// VolumeProjectChecked is the one bit that distinguishes them, set unconditionally by
// persistDeployVolumes below on every project consult regardless of its result — mirroring
// resolved_port/resolved_image's "charly-written state, never authored" pattern (R3, same shape).
func resolveDeployVolumes(ctx context.Context, ex *sdk.Executor, c *spec.PodConfigSetupRequest, dc **deploykit.DeployConfig) ([]spec.DeployVolume, error) {
	deployVolumes := parseVolumeFlags(c)
	if len(deployVolumes) == 0 {
		deployVolumes = parseVolumeEnv(c.Box)
	}
	if len(deployVolumes) > 0 {
		return deployVolumes, nil
	}
	if *dc != nil {
		if overlay, ok := (*dc).Deploy[spec.DeployKey(c.Box, c.Instance)]; ok && overlay.VolumeProjectChecked {
			// The project has already been consulted once for this key: the overlay is
			// authoritative, whether or not it carries a volume. Never re-consult the
			// project on this path (the round-2 perf/correctness regression this bit closes).
			return overlay.Volume, nil
		}
	}
	// The project has NOT yet been consulted for this key (whether or not an overlay entry
	// exists for OTHER reasons — ports, resource caps): consult it now, exactly once. The
	// result — found or not — is persisted below so every subsequent call takes the branch
	// above instead, regardless of what else touches this overlay entry in the meantime.
	projectVolumes, err := loadProjectVolume(ctx, ex, c.Box, c.Instance)
	if err != nil {
		return nil, fmt.Errorf("resolving project-declared volumes: %w", err)
	}
	deployVolumes = projectVolumes
	if err := persistDeployVolumes(ctx, ex, dc, c, deployVolumes); err != nil {
		return nil, fmt.Errorf("persisting project-declared volumes: %w", err)
	}
	return deployVolumes, nil
}

// directDeployMarker + its dir/path/write/remove/IsDirectDeploy mirror the former charly-core
// functions VERBATIM — plain ~/.config/charly/direct/<name>.json I/O, host-independent of
// placement (the plugin runs on the same host).
type directDeployMarker struct {
	ContainerName string `json:"container_name"`
	Image         string `json:"image"`
	Instance      string `json:"instance,omitempty"`
	ImageRef      string `json:"image_ref"`
	CreatedUTC    string `json:"created_utc"`
}

func directDeployMarkerDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolving user home: %w", err)
	}
	return filepath.Join(home, ".config", "charly", "direct"), nil
}

func directDeployMarkerPath(box, instance string) (string, error) {
	dir, err := directDeployMarkerDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, kit.ContainerNameInstance(box, instance)+".json"), nil
}

// IsDirectDeploy mirrors charly-core's function of the same name (moved with the pod_lifecycle
// files it's shared with — see pod_lifecycle_resolve.go step (ii)).
func IsDirectDeploy(box, instance string) bool {
	path, err := directDeployMarkerPath(box, instance)
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

func writeDirectDeployMarker(m directDeployMarker) error {
	path, err := directDeployMarkerPath(m.Image, m.Instance)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating direct-mode marker dir: %w", err)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// directRunArgs builds the direct-mode launch argv through the engine `start_plan` body. The
// former direct builder composed a podman-shaped argv and exec'd `podman` unconditionally, which
// meant a direct-mode deploy ignored the resolved engine (containerd/docker still ran podman).
// The engine is now a parameter, the argv comes from the engine class, and the caller executes
// that argv.
func directRunArgs(qcfg deploykit.QuadletConfig, bindMounts []deploykit.ResolvedBindMount, sel podSelection) ([]string, error) {
	name := kit.ContainerNameInstance(qcfg.BoxName, qcfg.Instance)
	network := qcfg.Network
	if network == "" {
		network = "charly"
	}
	argv, _, err := engineRunArgv(sel.Target, podEngineRun{
		Image: qcfg.ImageRef, Name: name, Network: network,
		Hostname: name, Restart: "always",
		Detach: true,
		UserNS: podUserNSFor(string(sel.Engine), len(bindMounts)),
		// The direct launch carries the same CDI device under the same keep-id mapping, so it needs
		// the derived devices-only spec and the read-only library binds (cdi_spec.go).
		ExtraArgs: keepIDGPUArgs(qcfg.GPU, qcfg.Security.Privileged, len(bindMounts)),
		UID:       qcfg.UID, GID: qcfg.GID,
		// The GPU fact reaches the launch here as it does in every other emitter: without it the
		// direct-mode argv carried no device while the deploy's own config said it had one, so
		// the user-namespace rule above would have been decided over a device that was never
		// injected.
		GPU:        qcfg.GPU,
		Ports:      localizedPorts(qcfg.Ports, qcfg.BindAddress),
		Volumes:    volumeArgs(qcfg.Volumes, bindMounts),
		Env:        keepIDGPUEnv(qcfg.Env, qcfg.GPU, qcfg.Security.Privileged, len(bindMounts)),
		EnvFiles:   envFiles(qcfg.EnvFile),
		Security:   qcfg.Security,
		Entrypoint: qcfg.Entrypoint,
	})
	return argv, err
}

// runConfigDirect mirrors the former BoxConfigSetupCmd.runConfigDirect, now engine-driven.
func runConfigDirect(rt *kit.ResolvedRuntime, sel podSelection, qcfg deploykit.QuadletConfig, bindMounts []deploykit.ResolvedBindMount, sidecars []deploykit.ResolvedSidecar, tunnelCfg *spec.TunnelConfig) error {
	if len(sidecars) > 0 {
		fmt.Fprintf(os.Stderr, "Warning: sidecars are not supported in direct mode (skipping); use run_mode=quadlet for sidecar deploys.\n")
	}
	if tunnelCfg != nil && tunnelCfg.Provider == "cloudflare" {
		fmt.Fprintf(os.Stderr, "Warning: cloudflare tunnel companion service requires systemd; tunnel will not be started in direct mode.\n")
	}
	if deploykit.HasEncryptedBindMounts(bindMounts) {
		fmt.Fprintf(os.Stderr, "Warning: encrypted bind mounts require systemd-run; encrypted volumes will not be initialized in direct mode.\n")
	}
	if rootfulUnsupported(sel.Target, rt.RunMode) {
		return rootfulRefusal(sel.Engine, rt.RunMode)
	}
	// The direct launch argv names a runtime handler; refuse one this venue cannot launch
	// before anything is stopped or removed (plugin-containerd#16).
	if err := ensureVenueRuntimeHandler(sel.Engine); err != nil {
		return err
	}
	engine := string(sel.Engine)
	name := kit.ContainerNameInstance(qcfg.BoxName, qcfg.Instance)
	stop := engineStopArgv(sel.Target, name)
	_ = exec.Command(stop[0], stop[1:]...).Run()
	rm := engineRemoveArgv(sel.Target, name)
	_ = exec.Command(rm[0], rm[1:]...).Run()
	args, err := directRunArgs(qcfg, bindMounts, sel)
	if err != nil {
		return err
	}
	cmd := exec.Command(args[0], args[1:]...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// The engine creates the container before it starts the task, so a failed launch may
		// leave it CREATED with its name held. Remove it with the SAME argv used above, so a
		// retry is not blocked by `name ... already used` (plugin-containerd#16).
		_ = exec.Command(rm[0], rm[1:]...).Run()
		return fmt.Errorf("%s run %s failed: %w\n%s", engine, name, err, strings.TrimSpace(string(out)))
	}
	cid := strings.TrimSpace(string(out))
	fmt.Fprintf(os.Stderr, "Started %s (direct mode, container=%s)\n", name, cid[:min(12, len(cid))])
	if err := writeDirectDeployMarker(directDeployMarker{
		ContainerName: name, Image: qcfg.BoxName, Instance: qcfg.Instance, ImageRef: qcfg.ImageRef,
		CreatedUTC: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not write direct-mode marker: %v\n", err)
	}
	return nil
}

// hasEncryptedBindMounts DELETED (Cutover B unit 2) — a duplicate of the now-shared
// deploykit.HasEncryptedBindMounts (sdk/deploykit/enc_probe.go); every call site repoints there.

// workspaceBindHost mirrors charly-core volumes.go's function of the same name.
func workspaceBindHost(bindMounts []deploykit.ResolvedBindMount) string {
	for _, bm := range bindMounts {
		if bm.Name == "workspace" {
			return bm.HostPath
		}
	}
	return ""
}

// tunnelConfigPath mirrors charly-core tunnel.go's function of the same name — pure
// ~/.config/charly/tunnels/<name>.yml path construction.
func tunnelConfigPath(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "charly", "tunnels", name+".yml")
}

// podConfigWriteSelf renders + writes the quadlet/pod/sidecar/tunnel files IN-PROCESS (the
// direction-flip runs INSIDE this same plugin now, so no OpConfigWrite round-trip is needed —
// renderAndWritePodConfig in config_write.go is the shared body OpConfigWrite also calls).
func podConfigWriteSelf(r spec.PodConfigWriteRequest) (spec.PodConfigWriteReply, error) {
	return renderAndWritePodConfig(r)
}

// sharedSeedLockDir is the state-root lock directory for shared-volume seeding.
func sharedSeedLockDir() (string, error) {
	root, err := storeroot.Dir(storeroot.RootState)
	if err != nil {
		return "", fmt.Errorf("resolving the state root for shared-volume locks: %w", err)
	}
	return filepath.Join(root, "locks"), nil
}

// provisionData mirrors the former BoxConfigSetupCmd.runConfig's data-provisioning block.
func provisionData(ctx context.Context, ex *sdk.Executor, rt *kit.ResolvedRuntime, c *spec.PodConfigSetupRequest, meta *spec.BoxMetadata, imageRef string, dc *deploykit.DeployConfig, bindMounts []deploykit.ResolvedBindMount, volumes []deploykit.VolumeMount, deployVolumes []spec.DeployVolume) error {
	dataMeta := meta
	dataRef := imageRef
	sel, err := resolvePodSelectionFromConfig(dc, c.Box, c.Instance, rt)
	if err != nil {
		return err
	}
	dataEngine := string(sel.Engine)

	if c.DataFrom != "" {
		dataRef = c.DataFrom
		if !strings.Contains(dataRef, ":") {
			if resolved, err := kit.ResolveNewestLocalCalVer(dataEngine, dataRef); err == nil && resolved != "" {
				dataRef = resolved
			}
		}
		if err := ensureImagePresent(ctx, ex, dataRef, sel.Target, c.Box); err != nil {
			return fmt.Errorf("extracting metadata from data image %s: %w", dataRef, err)
		}
		dm, err := deploykit.ExtractMetadata(dataEngine, dataRef)
		if err != nil || dm == nil {
			return fmt.Errorf("extracting metadata from data image %s: %w", dataRef, err)
		}
		dataMeta = dm
	}

	if len(dataMeta.DataEntries) == 0 {
		return nil
	}
	mode := deploykit.DataProvisionInitial
	if c.ForceSeed {
		mode = deploykit.DataProvisionForce
	} else {
		allSeeded := true
		for _, dvc := range deployVolumes {
			if !dvc.DataSeeded {
				allSeeded = false
				break
			}
		}
		if allSeeded && len(deployVolumes) > 0 {
			fmt.Fprintln(os.Stderr, "Data already provisioned (use --force-seed to re-provision)")
			return nil
		}
	}

	fmt.Fprintln(os.Stderr, "Provisioning data into volumes...")
	lockDir, err := sharedSeedLockDir()
	if err != nil {
		return err
	}
	seeded, err := deploykit.ProvisionData(dataEngine, dataRef, dataMeta, bindMounts, volumes, c.Box, c.Instance, lockDir, mode)
	if err != nil {
		return fmt.Errorf("data provisioning: %w", err)
	}
	if seeded == 0 {
		return nil
	}
	key := spec.DeployKey(c.Box, c.Instance)
	// Data provisioning is the LONGEST gap in the whole config run — it copies volume payloads out
	// of the image — so its seeded-state write must land on a re-read overlay, never on the dc this
	// function was handed before the copy started.
	if _, err := mutateDeploy(ctx, ex, "charly config data-seeded", func(d *deploykit.DeployConfig) (bool, error) {
		imgDeploy := d.Deploy[key]
		for i := range imgDeploy.Volume {
			for _, entry := range dataMeta.DataEntries {
				if imgDeploy.Volume[i].Name == entry.Volume {
					imgDeploy.Volume[i].DataSeeded = true
					imgDeploy.Volume[i].DataSource = dataRef
				}
			}
		}
		d.Deploy[key] = imgDeploy
		return true, nil
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not save data seeded state to charly.yml: %v\n", err)
		return nil
	}
	fmt.Fprintf(os.Stderr, "Provisioned data for %d volume(s)\n", seeded)
	return nil
}

// updateAllDeployedQuadlets mirrors the former charly-core function of the same name (moved
// wholesale, invoked from the setup flow's --update-all leaf via the SAME seams). charlyBin is
// the HOST-resolved charly binary path (resolveHostCharlyBin, threaded from the caller's own
// c.HostEnvJSON) — never re-derived here via os.Executable(), which would resolve to the PLUGIN
// binary for this out-of-process placement (the same bug class documented on resolveHostCharlyBin).
func updateAllDeployedQuadlets(ctx context.Context, ex *sdk.Executor, rt *kit.ResolvedRuntime, skipBox string, charlyBin string) error {
	// loaderkit.LoadHostDeployConfigViaExecutor (#55 coneC Unit C2 — this retired the former
	// host deploy-config loader-seam round-trip): the cycle-free plugin-side overlay
	// read, byte-identical to the 8 sibling rewires (plugin-deploy/ephemeral, plugin-pod/enc_cmd,
	// plugin-pod/remove_orchestration, plugin-status/nested_tree, plugin-substrate/status_flat).
	dc, err := loaderkit.LoadHostDeployConfigViaExecutor(ctx, ex)
	if err != nil || dc == nil {
		return nil
	}

	keys := make([]string, 0, len(dc.Deploy))
	for key := range dc.Deploy {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var updated []string
	for _, key := range keys {
		if key == skipBox {
			continue
		}
		boxName, instance := spec.ParseDeployKey(key)
		qdir, err := kit.QuadletDir()
		if err != nil {
			continue
		}
		qpath := filepath.Join(qdir, kit.QuadletFilenameInstance(boxName, instance))
		if _, err := os.Stat(qpath); os.IsNotExist(err) {
			continue
		}

		imageRef, _ := extractQuadletImageLine(qpath)
		if imageRef == "" {
			if _, ref, e := resolveDeployRefLocal(ctx, ex, boxName, "", "", ""); e == nil {
				imageRef = ref
			}
		}
		// Every entry resolves its OWN selection: a per-deploy `engine:`/`namespace:` in
		// the overlay must reach that entry's quadlet, not the runtime's global engine.
		updateSel, selErr := resolvePodSelectionFromConfig(dc, boxName, instance, rt)
		if selErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not resolve the engine for %s, skipping quadlet update: %v\n", key, selErr)
			continue
		}
		if err := ensureImagePresent(ctx, ex, imageRef, updateSel.Target, boxName); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not read metadata for %s, skipping quadlet update\n", key)
			continue
		}
		metaPtr, err := deploykit.ExtractMetadata(string(updateSel.Engine), imageRef)
		if err != nil || metaPtr == nil {
			continue
		}
		meta := *metaPtr
		deploykit.MergeDeployOntoMetadata(&meta, dc, boxName, instance)

		updateCtrName := kit.ContainerNameInstance(boxName, instance)
		updateAccepted := deploykit.AcceptedEnvSet(meta.EnvAccept, meta.EnvRequire)
		globalEnv := deploykit.GlobalEnvForImage(dc, spec.DeployKey(boxName, instance), updateCtrName, updateAccepted)
		envVars, err := kit.ResolveEnvVars(globalEnv, meta.Env, "", "", "", nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not resolve env for %s: %v\n", key, err)
			continue
		}
		envVars = kit.EnrichNoProxy(envVars, deploykit.DeployedContainerNames(dc))
		resolvedNetwork, _ := kit.ResolveNetwork(meta.Network, string(updateSel.Engine))

		// Device detection runs plugin-side (detect_devices.go). The former seam call passed an
		// empty request (NoAutoDetect=false, Engine="") and SWALLOWED the error — the
		// never-failing detectDevices helper matches that (a probe miss degrades to zero devices
		// + a stderr note, never aborts the batch).
		detected := detectDevices(ctx, ex, false, "")

		var deployVolumes []spec.DeployVolume
		var deploySidecarsRaw map[string]json.RawMessage
		if overlay, ok := dc.Deploy[key]; ok {
			deployVolumes = overlay.Volume
			deploySidecarsRaw = overlay.Sidecar
		}
		if err := deploykit.ValidateResolvedVolumes(meta.Box, boxName, instance, meta.Volume, deployVolumes); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: invalid volume placement for %s, skipping quadlet update: %v\n", key, err)
			continue
		}
		volumes, bindMounts := deploykit.ResolveVolumeBacking(meta.Box, boxName, instance, meta.Volume, deployVolumes, rt.EncryptedStoragePath, rt.VolumesPath)

		var quadletEnvFile string
		if overlay, ok := dc.Deploy[key]; ok && overlay.EnvFile != "" {
			quadletEnvFile = kit.ExpandHostHome(overlay.EnvFile)
		}
		if quadletEnvFile == "" {
			if wsHost := workspaceBindHost(bindMounts); wsHost != "" {
				wsEnvPath := filepath.Join(wsHost, ".env")
				if _, statErr := os.Stat(wsEnvPath); statErr == nil {
					quadletEnvFile = wsEnvPath
				}
			}
		}

		security := meta.Security
		if !security.Privileged {
			security.Devices = deploykit.AppendUnique(security.Devices, detected.Devices...)
			if detected.AMDGPU {
				security.GroupAdd = appendGroupsForAMDGPU(security.GroupAdd)
			}
		}
		envVars = appendAutoDetectedEnv(envVars, detected)

		provisioned, _, provResolutions, isKeyring, perr := resolvePodProvisionSecrets(ctx, ex, &meta, boxName, instance, string(updateSel.Engine), true, nil)
		if perr != nil {
			fmt.Fprintf(os.Stderr, "Warning: provisioning secrets for %s: %v\n", key, perr)
			continue
		}
		if len(meta.SecretRequire) > 0 {
			missing := 0
			for _, r := range provResolutions {
				if r.Required && !r.Resolved {
					missing++
				}
			}
			if missing > 0 {
				fmt.Fprintf(os.Stderr, "Warning: %s has %d unresolved secret_requires entries (quadlet regenerated; image may crashloop on restart)\n", key, missing)
			}
		}

		var tunnelCfg *spec.TunnelConfig
		if meta.Tunnel != nil {
			if tc := deploykit.TunnelConfigFromMetadata(&meta); tc != nil {
				tunnelCfg = tc
			}
		}

		var resolvedSidecars []deploykit.ResolvedSidecar
		podName := ""
		if len(deploySidecarsRaw) > 0 {
			scRes, err := resolvePodSidecars(ctx, ex, deploySidecarsRaw, deploykit.SidecarTemplatesOf(dc), nil, boxName, instance, string(updateSel.Engine), true, nil)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: resolving sidecars for %s: %v\n", key, err)
				continue
			}
			resolvedSidecars = scRes.Sidecars
			if len(resolvedSidecars) > 0 {
				podName = kit.PodNameInstance(boxName, instance)
			}
		}

		qcfg := deploykit.QuadletConfig{
			BoxName: boxName, Instance: instance, ImageRef: imageRef, Home: meta.Home, Ports: meta.Port,
			Volumes: volumes, BindMounts: bindMounts, GPU: detected.GPU, BindAddress: rt.BindAddress,
			Tunnel: tunnelCfg, UID: meta.UID, GID: meta.GID, Env: envVars, EnvFile: quadletEnvFile,
			Security: security, Network: resolvedNetwork, Status: meta.Status, Info: meta.Info,
			Entrypoint: kit.ResolveEntrypointFromMeta(&meta), Secrets: provisioned, CharlyBin: charlyBin,
			EncryptedMounts: deploykit.HasEncryptedBindMounts(bindMounts), KeyringBackend: isKeyring,
			PodName: podName, Sidecar: resolvedSidecars,
		}
		applyKeepIDGPU(&qcfg, security.Privileged)
		if quadletEnvFile != "" {
			qcfg.Env = append([]string{}, globalEnv...)
			qcfg.Env = appendAutoDetectedEnv(qcfg.Env, detected)
		}

		writeReq := spec.PodConfigWriteRequest{ContainerPath: qpath}
		if len(resolvedSidecars) > 0 {
			writeReq.PodPath = filepath.Join(qdir, kit.PodQuadletFilenameInstance(boxName, instance))
			writeReq.SidecarPaths = make(map[string]string, len(resolvedSidecars))
			for _, sc := range resolvedSidecars {
				writeReq.SidecarPaths[sc.Name] = filepath.Join(qdir, kit.SidecarQuadletFilenameInstance(boxName, instance, sc.Name))
			}
		}
		qcfgJSON, err := json.Marshal(qcfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not marshal config for %s: %v\n", key, err)
			continue
		}
		writeReq.PodConfigJSON = qcfgJSON
		if _, err := podConfigWriteSelf(writeReq); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not update quadlet for %s: %v\n", key, err)
			continue
		}
		updated = append(updated, key)
		fmt.Fprintf(os.Stderr, "Updated quadlet for %s\n", key)
	}

	if len(updated) > 0 {
		reloadCmd := exec.Command("systemctl", "--user", "daemon-reload")
		if output, err := reloadCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl daemon-reload failed: %w\n%s", err, strings.TrimSpace(string(output)))
		}
		fmt.Fprintf(os.Stderr, "Reloaded systemd user daemon\n")
		fmt.Fprintf(os.Stderr, "Restart affected services to pick up changes\n")
	}
	return nil
}

// extractQuadletImageLine was ported from charly-core's update_deploy_dispatch.go; that copy
// became a dead-code-radical-removal-batch deletion (zero real callers) — THIS copy is the
// live one. Pure regex read of an on-disk quadlet file.
func extractQuadletImageLine(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Image=") {
			return strings.TrimPrefix(line, "Image="), nil
		}
	}
	return "", nil
}

// runHook mirrors charly-core hooks.go's RunHook — pure exec.Command wrapper.
func runHook(engine, containerName, hookScript string, envVars []string) error {
	if hookScript == "" {
		return nil
	}
	args := []string{"exec"}
	args = append(args, envArgs(append([]string{"CHARLY_CONTAINER_NAME=" + containerName}, envVars...))...)
	args = append(args, containerName, "sh", "-c", hookScript)
	cmd := exec.Command(engine, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	fmt.Fprintf(os.Stderr, "Running hook in %s...\n", containerName)
	return cmd.Run()
}

// prepareQuadletEnv mirrors the former BoxConfigSetupCmd.prepareQuadletEnv.
func prepareQuadletEnv(c *spec.PodConfigSetupRequest, dc *deploykit.DeployConfig, bindMounts []deploykit.ResolvedBindMount) string {
	var quadletEnvFile string
	if c.EnvFile != "" {
		if abs, err := filepath.Abs(c.EnvFile); err == nil {
			quadletEnvFile = abs
		}
	}
	if quadletEnvFile == "" && dc != nil {
		if overlay, ok := dc.Deploy[spec.DeployKey(c.Box, c.Instance)]; ok && overlay.EnvFile != "" {
			quadletEnvFile = kit.ExpandHostHome(overlay.EnvFile)
		}
	}
	if quadletEnvFile == "" {
		if wsHost := workspaceBindHost(bindMounts); wsHost != "" {
			wsEnvPath := filepath.Join(wsHost, ".env")
			if _, statErr := os.Stat(wsEnvPath); statErr == nil {
				quadletEnvFile = wsEnvPath
			}
		}
	}
	return quadletEnvFile
}

// removeDirectDeployMarker mirrors charly-core's function of the same name.
func removeDirectDeployMarker(box, instance string) error {
	path, err := directDeployMarkerPath(box, instance)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// resolveBoxName mirrors charly-core commands.go's function of the same name.
func resolveBoxName(box string) string {
	ref := kit.StripURLScheme(box)
	if spec.IsRemoteImageRef(ref) {
		return spec.ParseRemoteRef(ref).Name
	}
	return box
}

// findPodSidecarQuadlets is a pure on-disk quadlet-dir scan (Pod=<podName>.pod directive match)
// for `charly config remove`'s sidecar sweep. charly-core's OWN former twin of the same name
// (charly/sidecar.go) was deleted as dead code (Cutover B unit 2) — it had zero production callers
// even before that deletion, having been superseded by `charly remove`'s own charly.yml-driven
// resolveSidecarNames (candy/plugin-pod/remove_orchestration.go) — so THIS function is not a
// mirror of anything anymore, just this verb's own scan.
func findPodSidecarQuadlets(qdir, podName, mainContainerFile string) ([]string, error) {
	expected := fmt.Sprintf("Pod=%s.pod", podName)
	entries, err := os.ReadDir(qdir)
	if err != nil {
		return nil, err
	}
	var matches []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".container") || name == mainContainerFile {
			continue
		}
		content, rErr := os.ReadFile(filepath.Join(qdir, name))
		if rErr != nil {
			continue
		}
		for _, line := range strings.Split(string(content), "\n") {
			if strings.TrimSpace(line) == expected {
				matches = append(matches, name)
				break
			}
		}
	}
	return matches, nil
}

// parseVolumeFlagsCLI mirrors charly-core volumes.go's parseVolumeFlagsStandalone — the shared
// --volume/--bind CLI parser `charly shell`/`charly start` (direct mode) use.
func parseVolumeFlagsCLI(volumeFlags, bindFlags []string) []spec.DeployVolume {
	var configs []spec.DeployVolume
	seen := make(map[string]bool)
	for _, v := range volumeFlags {
		parts := strings.SplitN(v, ":", 3)
		dv := spec.DeployVolume{Name: parts[0]}
		if len(parts) >= 2 {
			dv.Type = parts[1]
		}
		if len(parts) >= 3 {
			dv.Host = parts[2]
		}
		if dv.Type == "" {
			dv.Type = "volume"
		}
		if dv.Type == "encrypt" {
			dv.Type = "encrypted"
		}
		if !seen[dv.Name] {
			configs = append(configs, dv)
			seen[dv.Name] = true
		}
	}
	for _, b := range bindFlags {
		if seen[b] || seen[strings.SplitN(b, "=", 2)[0]] {
			continue
		}
		if before, after, ok := strings.Cut(b, "="); ok {
			host := after
			if host == "." {
				if abs, err := filepath.Abs(host); err == nil {
					host = abs
				}
			}
			configs = append(configs, spec.DeployVolume{Name: before, Type: "bind", Host: host})
			seen[before] = true
		} else {
			configs = append(configs, spec.DeployVolume{Name: b, Type: "bind"})
			seen[b] = true
		}
	}
	return configs
}

// mergeVolumeConfigsLocal mirrors charly-core volumes.go's mergeVolumeConfigs — CLI overrides win
// by name over charly.yml volume configs.
func mergeVolumeConfigsLocal(base, overrides []spec.DeployVolume) []spec.DeployVolume {
	if len(overrides) == 0 {
		return base
	}
	var result []spec.DeployVolume
	seen := make(map[string]bool)
	for _, o := range overrides {
		result = append(result, o)
		seen[o.Name] = true
	}
	for _, b := range base {
		if !seen[b.Name] {
			result = append(result, b)
		}
	}
	return result
}

// isEncryptedMountedLocal/cipherPopulatedPlainEmptyLocal/verifyBindMountsLocal DELETED (Cutover
// B unit 2): these were hand-duplicated copies of charly-core's enc.go functions (a genuine R3
// violation — the originals weren't movable as a whole at the time). The originals are now
// portable and live in sdk/deploykit (enc_probe.go) as IsEncryptedMounted/CipherPopulatedPlainEmpty/
// VerifyBindMounts — every call site below repoints there directly, one shared implementation.

// buildStartArgs is the pod's detached-launch argv builder for the direct run mode. It routes
// through the engine `start_plan` body (engine_ops.go): the engine word selects the binary, the
// keep-id fact, the GPU flag style and the runtime handler, so a containerd/docker deploy no
// longer runs a podman argv. rootful selects the engine's mode-specific workload-user fact.
func buildStartArgs(sel podSelection, imageRef string, uid, gid int, ports []string, name string, volumes []deploykit.VolumeMount, bindMounts []deploykit.ResolvedBindMount, gpu bool, bindAddr string, envVars []string, security spec.SecurityConfig, entrypoint []string, workingDir string, network ...string) ([]string, error) {
	net := ""
	if len(network) > 0 {
		net = network[0]
	}
	argv, _, err := engineRunArgv(sel.Target, podEngineRun{
		Image: imageRef, Name: name, Network: net,
		WorkingDir: workingDir, Hostname: name,
		Detach: true, Remove: true,
		UserNS: podUserNSFor(string(sel.Engine), len(bindMounts)),
		UID:    uid, GID: gid,
		Ports:      localizedPorts(ports, bindAddr),
		Volumes:    volumeArgs(volumes, bindMounts),
		Env:        keepIDGPUEnv(envVars, gpu, security.Privileged, len(bindMounts)),
		Security:   security,
		GPU:        gpu,
		Entrypoint: entrypoint,
		ExtraArgs:  keepIDGPUArgs(gpu, security.Privileged, len(bindMounts)),
	})
	return argv, err
}

// appendGroupsForAMDGPU / appendAutoDetectedEnv / appendEnvUnique were ported from
// charly-core's devices.go; that copy became a dead-code-radical-removal-batch deletion
// (zero real callers once pod config-setup moved here) — THIS copy is the live one.
func appendGroupsForAMDGPU(groups []string) []string {
	for _, g := range groups {
		if g == "keep-groups" {
			return groups
		}
	}
	return append(groups, "keep-groups")
}

func appendAutoDetectedEnv(envVars []string, detected spec.DetectedDevices) []string {
	if detected.AMDGPU && detected.AMDGFXVersion != "" {
		envVars = appendEnvUnique(envVars, "HSA_OVERRIDE_GFX_VERSION="+detected.AMDGFXVersion)
	}
	if detected.RenderNode != "" {
		envVars = appendEnvUnique(envVars, "DRINODE="+detected.RenderNode)
		envVars = appendEnvUnique(envVars, "DRI_NODE="+detected.RenderNode)
	}
	return envVars
}

func appendEnvUnique(envVars []string, kv string) []string {
	key := strings.SplitN(kv, "=", 2)[0] + "="
	for _, e := range envVars {
		if strings.HasPrefix(e, key) {
			return envVars
		}
	}
	return append(envVars, kv)
}
