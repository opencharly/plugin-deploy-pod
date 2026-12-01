package deploypod

import (
	"context"
	"fmt"
	"strings"

	"github.com/opencharly/sdk"
)

// brokenCDIKeepIDPodman names the podman release whose CDI injection fails under a keep-id
// user namespace: it applies MOUNT_ATTR_IDMAP to the CDI spec's file mounts, which a rootless
// container cannot do on a host-owned superblock (`mount_setattr … Operation not permitted`,
// exit 126). podman 6.1.4 and 6.2.1 inject the same spec cleanly — measured by swapping only the
// podman binary on one host and one image (opencharly/plugin-deploy-pod#127).
const brokenCDIKeepIDPodman = "6.2.0"

// cdiKeepIDPreflight refuses a GPU unit that the running engine cannot start: a keep-id podman
// unit carrying a CDI device on podman 6.2.0. It is the D-HW-6 preflight for the CDI grant —
// the refusal comes before anything is written, naming the remedy, instead of a unit that dies at
// its first start. versionOut is the engine's own `--version` output.
func cdiKeepIDPreflight(engine string, gpu bool, versionOut string) error {
	if !gpu || engine != "podman" || !podUserNSFor(engine).keepID() {
		return nil
	}
	fields := strings.Fields(strings.TrimSpace(versionOut))
	if len(fields) == 0 || fields[len(fields)-1] != brokenCDIKeepIDPodman {
		return nil
	}
	return fmt.Errorf("podman %s cannot inject a CDI GPU device under the keep-id user namespace "+
		"(it idmaps the CDI spec's mounts: mount_setattr EPERM, exit 126); podman %s and later "+
		"fix it — upgrade podman", brokenCDIKeepIDPodman, "6.2.1")
}

// runCDIKeepIDPreflight runs cdiKeepIDPreflight against the engine on the venue, over the
// plugin's reverse channel. A probe that cannot run is not a refusal: the preflight only refuses
// the one version it knows to be broken.
func runCDIKeepIDPreflight(ctx context.Context, ex *sdk.Executor, engine string, gpu bool) error {
	if ex == nil || !gpu || engine != "podman" {
		return nil
	}
	out, _, code, err := ex.RunCapture(ctx, "podman --version")
	if err != nil || code != 0 {
		return nil
	}
	return cdiKeepIDPreflight(engine, gpu, out)
}
