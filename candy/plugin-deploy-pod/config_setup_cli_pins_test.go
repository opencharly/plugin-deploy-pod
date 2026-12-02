package deploypod

import (
	"context"
	"testing"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/spec/spec"
)

// TestResolveDeployPublications_HonoursCLIPinsOnAFreshDeploy pins plugin-deploy-pod#52: the
// operator's `--publish` pins arrive on the FIRST config of a deploy, when the entry has no record yet.
// Port resolution ran BEFORE the CLI overrides were merged, so the resolver saw no pin, the
// auto-allocation was persisted as the deploy's port record, and the quadlet published THAT — the pin
// was accepted, printed, and silently dropped. Re-running the identical command honoured it,
// which is what hid the bug.
func TestResolveDeployPublications_HonoursCLIPinsOnAFreshDeploy(t *testing.T) {
	saveStub := &saveDeployStub{}
	saveStub.install(t)
	ex := sdk.NewInProcExecutor(&fakeVolumeExecutorServiceClient{})
	meta := &spec.BoxMetadata{Endpoint: map[string]spec.Endpoint{"web": {Port: 8080, Transport: "tcp"}}}

	var dc *deploykit.DeployConfig // nil: a deploy's first-ever config
	key := spec.DeployKey("fresh-pin", "")

	got, err := resolveDeployPublications(context.Background(), ex, &dc, key, meta, map[string]spec.Publication{"web": {Address: "127.0.0.1", Port: &spec.PublicationPort{Pinned: 18080}}})
	if err != nil {
		t.Fatalf("resolveDeployPublications() error = %v", err)
	}
	rec := dc.Deploy[key].Publication["web"]
	if rec.Port != 18080 || rec.Mode != "pinned" || got["web"] != rec {
		t.Fatalf("recorded publication %+v, want the CLI pin 18080 — the pin must reach the FIRST resolution, not only a re-run", rec)
	}
}

// TestResolveDeployPublications_CLIPinWinsOverAuthorPin pins the precedence: the CLI's `--publish`
// is the top layer (D-DEF-3 layer 1), so it overrides an authored `publish:` pin for the same endpoint.
func TestResolveDeployPublications_CLIPinWinsOverAuthorPin(t *testing.T) {
	saveStub := &saveDeployStub{}
	saveStub.install(t)
	ex := sdk.NewInProcExecutor(&fakeVolumeExecutorServiceClient{})
	meta := &spec.BoxMetadata{Endpoint: map[string]spec.Endpoint{"web": {Port: 8080, Transport: "tcp"}}}

	key := spec.DeployKey("author-vs-cli", "")
	dc := &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{
		key: {Target: "pod", Image: "demo", Publish: map[string]spec.Publication{"web": {Address: "127.0.0.1", Port: &spec.PublicationPort{Pinned: 19000}}}},
	}}
	saveStub.disk = dc

	if _, err := resolveDeployPublications(context.Background(), ex, &dc, key, meta, map[string]spec.Publication{"web": {Address: "127.0.0.1", Port: &spec.PublicationPort{Pinned: 18080}}}); err != nil {
		t.Fatalf("resolveDeployPublications() error = %v", err)
	}
	if rec := dc.Deploy[key].Publication["web"]; rec.Port != 18080 {
		t.Fatalf("recorded publication %+v, want the CLI pin's 18080 to win over the authored 19000", rec)
	}
}
