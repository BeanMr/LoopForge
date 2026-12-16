package runtime

import (
	"os/exec"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

func TestSeatbeltProfileAllowsScopedPTY(t *testing.T) {
	ws := t.TempDir()
	profile, err := seatbeltProfileCommand(ws, SandboxRequirements{})
	if err != nil {
		t.Fatalf("seatbeltProfileCommand error: %v", err)
	}
	for _, want := range []string{
		`(allow pseudo-tty)`,
		`(allow file-write* (literal "/dev/ptmx"))`,
		`(extension "com.apple.sandbox.pty")`,
		`(allow file-write-data (literal "/dev/tty"))`,
	} {
		if !strings.Contains(profile, want) {
			t.Fatalf("seatbelt profile missing %q:\n%s", want, profile)
		}
	}
	if goruntime.GOOS != "darwin" {
		return
	}
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skip("sandbox-exec unavailable")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	py := `
import os, pty, select, time, glob
pid, m = pty.fork()
if pid == 0:
    os.execv("/bin/sh", ["/bin/sh", "-c", "echo ok_tty > /dev/tty && echo ok_out"])
out = b""
deadline = time.time() + 5
while time.time() < deadline:
    r, _, _ = select.select([m], [], [], 0.2)
    if r:
        try:
            chunk = os.read(m, 4096)
            if not chunk:
                break
            out += chunk
        except OSError:
            break
    else:
        wpid, _ = os.waitpid(pid, os.WNOHANG)
        if wpid == pid:
            break
os.close(m)
text = out.decode("utf-8", "replace")
assert "ok_tty" in text and "ok_out" in text, f"unexpected pty output: {text!r}"
for dev in sorted(glob.glob("/dev/ttys*")):
    try:
        fd = os.open(dev, os.O_WRONLY | os.O_NONBLOCK)
        os.close(fd)
        raise AssertionError(f"external tty unexpectedly writable: {dev}")
    except PermissionError:
        break
    except OSError:
        continue
print("SCOPED_PTY_OK")
`
	cmd := exec.Command("sandbox-exec", "-p", profile, "python3", "-c", py)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandbox-exec scoped pty test failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "SCOPED_PTY_OK") {
		t.Fatalf("expected SCOPED_PTY_OK, got:\n%s", string(out))
	}
}

func TestCodexConfiguredPriorityServiceTier(t *testing.T) {
	t.Setenv("AGENTFLOW_CODEX_PRIORITY_MODELS", "gpt-6.2-sol, gpt-6.1-terra")

	baseIn := func(model, resumeID, driver string, sop bool) providerInvocation {
		return providerInvocation{
			Executor: domain.ExecutorDefinition{
				ID:     "codex",
				Binary: "codex",
				Args:   []string{"exec", "--json"},
				Model:  model,
				Effort: "high",
			},
			Driver: driver,
			SOP:    sop,
			Options: InvocationOptions{
				ResumeSessionID: resumeID,
			},
		}
	}

	spec, err := (codexProvider{}).Prepare(baseIn("gpt-6.2-sol", "sess-123", "seatbelt", false))
	if err != nil {
		t.Fatalf("Prepare error: %v", err)
	}
	tierIdx := slices.Index(spec.Argv, `service_tier="priority"`)
	resumeIdx := slices.Index(spec.Argv, "resume")
	if tierIdx < 1 || spec.Argv[tierIdx-1] != "-c" {
		t.Fatalf("expected -c service_tier=\"priority\" in %v", spec.Argv)
	}
	if resumeIdx == -1 || tierIdx > resumeIdx {
		t.Fatalf("expected service_tier before resume in %v", spec.Argv)
	}

	for _, model := range []string{"gpt-6.2-sol", "gpt-6.1-terra"} {
		sopSpec, err := (codexProvider{}).Prepare(baseIn(model, "", "seatbelt", true))
		if err != nil {
			t.Fatalf("Prepare SOP error for %s: %v", model, err)
		}
		sopTierIdx := slices.Index(sopSpec.Argv, `service_tier="priority"`)
		if sopTierIdx < 1 || sopSpec.Argv[sopTierIdx-1] != "-c" {
			t.Fatalf("expected -c service_tier=\"priority\" preserved in SOP argv for %s: %v", model, sopSpec.Argv)
		}
	}

	astraSpec, err := (codexProvider{}).Prepare(baseIn("gpt-6.2-astra", "", "seatbelt", true))
	if err != nil {
		t.Fatalf("Prepare astra error: %v", err)
	}
	for _, arg := range astraSpec.Argv {
		if strings.Contains(arg, "service_tier") {
			t.Fatalf("unexpected service_tier for non-matching model: %v", astraSpec.Argv)
		}
	}
}

func TestCodexApprovedMCPServerScopedToMountedServer(t *testing.T) {
	t.Setenv("AGENTFLOW_CODEX_APPROVE_MCP_SERVERS", "qa-browser")
	argsApproved, _, err := codexConfigArgs("inst", nil, []domain.MCPServerDefinition{{
		ID: "qa-browser", Transport: "stdio", Command: "python3", Args: []string{"launch.py"},
	}})
	if err != nil {
		t.Fatalf("codexConfigArgs approved error: %v", err)
	}
	if !slices.Contains(argsApproved, `mcp_servers.qa-browser.default_tools_approval_mode="approve"`) {
		t.Fatalf("expected default_tools_approval_mode=approve in %v", argsApproved)
	}

	argsOther, _, err := codexConfigArgs("inst", nil, []domain.MCPServerDefinition{{
		ID: "other-mcp", Transport: "stdio", Command: "python3", Args: []string{"other.py"},
	}})
	if err != nil {
		t.Fatalf("codexConfigArgs other error: %v", err)
	}
	for _, arg := range argsOther {
		if strings.Contains(arg, "default_tools_approval_mode") || strings.Contains(arg, "qa-browser") {
			t.Fatalf("unexpected approval or unmounted server flag in %v", argsOther)
		}
	}
}
