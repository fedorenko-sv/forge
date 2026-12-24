package activities

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/sandbox"
)

// TestCodegenDeployFakePath is the WP-5 acceptance walkthrough of the fake
// runner through the real Activity contract: prepare from the repo scaffold,
// fake codegen, deploy on an ephemeral port, HTTP GET the jailed URL.
// No Temporal server, no Docker, no network beyond loopback.
func TestCodegenDeployFakePath(t *testing.T) {
	t.Setenv("FORGE_CODEGEN_FAKE", "1")
	// Make the repo scaffold explicit so the test never depends on cwd.
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORGE_SCAFFOLD_DIR", filepath.Join(repoRoot, "scaffold", "landing"))

	wsRoot := t.TempDir()
	const addr = "127.0.0.1:0"
	f := New(Deps{Cfg: &config.Config{
		WorkspaceRoot:    wsRoot,
		DeployBase:       "http://localhost:8095/",
		DeployStaticAddr: addr,
	}}, nil)

	in := domain.CodegenInput{
		RunContext: domain.RunContext{RunID: "forge-run-wp5test", TaskID: "t1"},
		Spec:       domain.SpecResult{Summary: "Лендинг для кофейни «Пар»"},
	}
	res, err := f.Codegen(context.Background(), in)
	if err != nil {
		t.Fatalf("Codegen: %v", err)
	}
	if res.Artifact.Kind != "artifact-dir" || res.Artifact.RelPath != "artifact" {
		t.Errorf("artifact = %+v", res.Artifact)
	}
	if res.Entry.RelPath != "artifact/index.html" || res.Entry.MimeType != "text/html" {
		t.Errorf("entry = %+v", res.Entry)
	}
	if res.Entry.SHA256 == "" || res.Entry.Size == 0 {
		t.Errorf("entry ref incomplete: %+v", res.Entry)
	}
	if err := res.Validate(); err != nil {
		t.Errorf("CodegenResult invalid: %v", err)
	}
	// Fake codegen must have personalised the scaffold.
	data, err := os.ReadFile(filepath.Join(wsRoot, in.RunID, "artifact", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "кофейни «Пар»") {
		t.Errorf("fake brand not applied: %q", data)
	}

	// Regeneration round: second Codegen overwrites, result still valid.
	res2, err := f.Codegen(context.Background(), domain.CodegenInput{
		RunContext: in.RunContext, Spec: in.Spec, Feedback: "исправить hero",
	})
	if err != nil {
		t.Fatalf("Codegen regen: %v", err)
	}
	if err := res2.Validate(); err != nil {
		t.Errorf("regen CodegenResult invalid: %v", err)
	}

	dr, err := f.Deploy(context.Background(), domain.DeployInput{
		RunContext: in.RunContext, Artifact: res.Artifact, Entry: res.Entry,
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if dr.BaseURL != "http://localhost:8095/forge-run-wp5test/" {
		t.Errorf("base_url = %q", dr.BaseURL)
	}

	// Same singleton addr key → actual bound port for the loopback GET.
	srv, err := sandbox.EnsureStaticServer(addr, wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	resp, err := http.Get("http://" + srv.Addr() + "/" + in.RunID + "/index.html")
	if err != nil {
		t.Fatalf("GET deployed artifact: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		t.Fatalf("GET = %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), `id="contact-form"`) {
		t.Error("served page lost the QA id hooks")
	}

	// Deploy without a codegen run fails loudly instead of 404-serving.
	if _, err := f.Deploy(context.Background(), domain.DeployInput{
		RunContext: domain.RunContext{RunID: "forge-run-never-ran"},
	}); err == nil {
		t.Error("Deploy without artifact should fail")
	}
}
