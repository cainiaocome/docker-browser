package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func repoPath(t *testing.T, parts ...string) string {
	t.Helper()
	base, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(append([]string{base}, parts...)...)
}

func readRepo(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestShellScriptsAreExecutableAndValid(t *testing.T) {
	matches, err := filepath.Glob(repoPath(t, "scripts", "*.sh"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("scripts: %v %v", matches, err)
	}
	for _, script := range matches {
		info, err := os.Stat(script)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Errorf("%s is not executable", filepath.Base(script))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, "bash", "-n", script)
		output, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Errorf("%s: %v: %s", filepath.Base(script), err, output)
		}
	}
}

func TestEntrypointRejectsUnknownRole(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", repoPath(t, "scripts", "entrypoint.sh"), "bogus")
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("expected non-zero exit")
	}
	text := string(output)
	if !strings.Contains(text, "Unknown role") || !strings.Contains(text, "controller") || !strings.Contains(text, "runtime") {
		t.Fatalf("output = %q", text)
	}
	entrypoint := readRepo(t, repoPath(t, "scripts", "entrypoint.sh"))
	if !strings.Contains(entrypoint, "/opt/docker-browser/docker-browser") || strings.Contains(entrypoint, "uvicorn") {
		t.Fatalf("entrypoint should exec the static Go binary:\n%s", entrypoint)
	}
}

func TestAdminInlineJavaScriptParses(t *testing.T) {
	html := readRepo(t, repoPath(t, "src", "internal", "server", "static", "admin", "index.html"))
	for _, expected := range []string{
		">Copy CDP URL</button>",
		`document.execCommand("copy")`,
		`id="settings-btn"`,
		`id="settings-overlay"`,
		`id="settings-form"`,
		`id="set-dark-mode"`,
		`id="set-gpu"`,
		`id="set-ticket-ttl"`,
		`id="set-extension-ids"`,
		`id="set-public-url"`,
		`extension_ids`,
		`public_url`,
		`/api/settings`,
		"Reset to .env defaults",
	} {
		if !strings.Contains(html, expected) {
			t.Errorf("admin HTML missing %q", expected)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	scriptPattern := regexp.MustCompile(`(?s)<script[^>]*>(.*?)</script>`)
	matches := scriptPattern.FindAllStringSubmatch(html, -1)
	if len(matches) == 0 {
		t.Fatal("expected inline admin JavaScript")
	}
	for index, match := range matches {
		if strings.TrimSpace(match[1]) == "" {
			continue
		}
		path := filepath.Join(t.TempDir(), "admin-inline-"+string(rune('0'+index))+".js")
		if err := os.WriteFile(path, []byte(match[1]), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cmd := exec.CommandContext(ctx, node, "--check", path)
		output, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Errorf("admin script %d failed syntax check: %v: %s", index, err, output)
		}
	}
}

func TestDockerfileAndComposeReferenceExpectedAssets(t *testing.T) {
	dockerfile := readRepo(t, repoPath(t, "Dockerfile"))
	for _, expected := range []string{
		"FROM golang:", "CGO_ENABLED=0", "go build", "debian:bookworm-slim",
		"docker-browser", "COPY src ./src", "COPY scripts ./scripts", "COPY runtime ./runtime",
		"tint2", "x11-xserver-utils", "EXPOSE 8000",
		`ENTRYPOINT ["/opt/docker-browser/scripts/entrypoint.sh"]`, `CMD ["controller"]`,
	} {
		if !strings.Contains(dockerfile, expected) {
			t.Errorf("Dockerfile missing %q", expected)
		}
	}
	if strings.Contains(dockerfile, "pip install") || strings.Contains(dockerfile, "FROM python:") {
		t.Fatal("Dockerfile still includes Python build steps")
	}
	compose := readRepo(t, repoPath(t, "compose.yaml"))
	for _, expected := range []string{
		"ghcr.io/cainiaocome/docker-browser", "/var/run/docker.sock:/var/run/docker.sock",
		"8000", "healthcheck",
	} {
		if !strings.Contains(compose, expected) {
			t.Errorf("compose missing %q", expected)
		}
	}
}

func TestRuntimeSupervisorReferencesExistingScripts(t *testing.T) {
	config := readRepo(t, repoPath(t, "runtime", "supervisord.conf"))
	scriptPattern := regexp.MustCompile(`/opt/docker-browser/scripts/([A-Za-z0-9_.-]+)`)
	matches := scriptPattern.FindAllStringSubmatch(config, -1)
	if len(matches) == 0 {
		t.Fatal("expected referenced scripts")
	}
	for _, match := range matches {
		if _, err := os.Stat(repoPath(t, "scripts", match[1])); err != nil {
			t.Errorf("supervisord references missing script %s", match[1])
		}
	}
	for _, program := range []string{"xvfb", "openbox", "tint2", "chromium", "socat-cdp", "x11vnc", "novnc"} {
		if !strings.Contains(config, "[program:"+program+"]") {
			t.Errorf("supervisord missing [program:%s]", program)
		}
	}
}

func TestNoVNCAndVNCPortsMatchControllerDefaults(t *testing.T) {
	novnc := readRepo(t, repoPath(t, "scripts", "start_novnc.sh"))
	x11vnc := readRepo(t, repoPath(t, "scripts", "start_x11vnc.sh"))
	if !strings.Contains(novnc, `NOVNC_PORT="${NOVNC_PORT:-6080}"`) ||
		!strings.Contains(novnc, `VNC_PORT="${VNC_PORT:-5900}"`) ||
		!strings.Contains(x11vnc, `VNC_PORT="${VNC_PORT:-5900}"`) ||
		!strings.Contains(x11vnc, "-nobell") ||
		!strings.Contains(novnc, `127.0.0.1:${VNC_PORT}`) {
		t.Fatal("noVNC/VNC port or bell configuration mismatch")
	}
}

func TestChromiumDarkModeDefaultAndOverrideAreSupported(t *testing.T) {
	chromium := readRepo(t, repoPath(t, "scripts", "start_chromium.sh"))
	runtimeScript := readRepo(t, repoPath(t, "scripts", "runtime.sh"))
	for _, expected := range []string{
		`BROWSER_DARK_MODE="${BROWSER_DARK_MODE:-true}"`, "WebContentsForceDark", "--force-dark-mode", `case "${BROWSER_DARK_MODE,,}" in`,
	} {
		if !strings.Contains(chromium, expected) {
			t.Errorf("start_chromium.sh missing %q", expected)
		}
	}
	if !strings.Contains(runtimeScript, `BROWSER_DARK_MODE="${BROWSER_DARK_MODE:-true}"`) {
		t.Error("runtime.sh missing dark mode default")
	}
}

func TestChromiumExtensionPolicyConfiguration(t *testing.T) {
	runtimeScript := readRepo(t, repoPath(t, "scripts", "runtime.sh"))
	for _, expected := range []string{
		`BROWSER_EXTENSION_POLICY_JSON`, "/etc/chromium/policies/managed/docker-browser.json",
	} {
		if !strings.Contains(runtimeScript, expected) {
			t.Errorf("runtime.sh missing %q", expected)
		}
	}
	chromium := readRepo(t, repoPath(t, "scripts", "start_chromium.sh"))
	for _, expected := range []string{
		`if [ -z "${BROWSER_EXTENSION_POLICY_JSON:-}" ]`, `NETWORK_FLAGS+=("--disable-background-networking")`,
		`"${NETWORK_FLAGS[@]+"${NETWORK_FLAGS[@]}"}"`,
	} {
		if !strings.Contains(chromium, expected) {
			t.Errorf("start_chromium.sh missing %q", expected)
		}
	}
	compose := readRepo(t, repoPath(t, "compose.yaml"))
	if !strings.Contains(compose, "BROWSER_EXTENSION_IDS:") {
		t.Error("compose missing BROWSER_EXTENSION_IDS")
	}
}

func TestLightweightDesktopPanelAndBackground(t *testing.T) {
	tint2 := readRepo(t, repoPath(t, "runtime", "tint2rc"))
	for _, expected := range []string{
		"panel_items = TC", "panel_position = bottom center horizontal",
		"taskbar_mode = single_desktop", "mouse_left = toggle_iconify",
	} {
		if !strings.Contains(tint2, expected) {
			t.Errorf("tint2rc missing %q", expected)
		}
	}
	if strings.Contains(tint2, "panel_shadow") || strings.Contains(tint2, "wm_strut") {
		t.Error("tint2rc contains unsupported options")
	}
	openbox := readRepo(t, repoPath(t, "scripts", "start_openbox.sh"))
	if !strings.Contains(openbox, `xsetroot -solid "#0b1220"`) {
		t.Error("openbox background missing")
	}
	openboxRC := readRepo(t, repoPath(t, "runtime", "openbox-rc.xml"))
	if !strings.Contains(openboxRC, "<application class=\"*\">\n      <decor>no</decor>\n    </application>") {
		t.Error("openbox wildcard rule changed")
	}
	startTint2 := repoPath(t, "scripts", "start_tint2.sh")
	info, err := os.Stat(startTint2)
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatal("start_tint2.sh not executable")
	}
	if !strings.Contains(readRepo(t, startTint2), "exec tint2 -c /opt/docker-browser/runtime/tint2rc") {
		t.Error("start_tint2.sh does not launch tint2")
	}
}

func TestEnvFileIsIgnored(t *testing.T) {
	gitignore := readRepo(t, repoPath(t, ".gitignore"))
	lines := strings.Split(gitignore, "\n")
	hasEnv := false
	hasExample := false
	for _, line := range lines {
		if line == ".env" {
			hasEnv = true
		}
		if line == "!.env.example" {
			hasExample = true
		}
	}
	if !hasEnv || !hasExample {
		t.Fatalf(".gitignore missing env rules: %v", lines)
	}
}

func TestMakefileRemovesManagedSandboxesBeforeComposeDown(t *testing.T) {
	makefile := readRepo(t, repoPath(t, "Makefile"))
	help := makefile
	if !strings.Contains(help, "make down") || !strings.Contains(help, "make destroy") {
		t.Fatal("Makefile help missing lifecycle targets")
	}
	for _, expected := range []string{
		"cleanup-sandboxes:",
		"docker ps -aq --filter label=docker-browser.managed=true",
		"docker rm -f $$containers",
		"down: cleanup-sandboxes",
		"destroy: cleanup-sandboxes",
		"$(COMPOSE) down -v --remove-orphans",
	} {
		if !strings.Contains(makefile, expected) {
			t.Errorf("Makefile missing %q", expected)
		}
	}
	if !strings.Contains(strings.ToLower(makefile), "browser sandbox containers") ||
		!strings.Contains(strings.ToLower(makefile), "deletes all data") {
		t.Error("Makefile help should explain down/destroy data behavior")
	}
}
