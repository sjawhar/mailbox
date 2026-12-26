package e2e

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type synchronizedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// skipOutsideCI skips t, or fails it where CI is set: CI runs go test
// without -v, so a skipped row would read as a passing job.
func skipOutsideCI(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatal(reason + "; CI must run this row")
	}
	t.Skip(reason)
}

// TestMCPAccountTUIUsesRESTAndOneShotUsesMCP runs the TUI in a PTY that
// util-linux script opens, since CI runners have no tmux.
func TestMCPAccountTUIUsesRESTAndOneShotUsesMCP(t *testing.T) {
	script, err := exec.LookPath("script")
	if err != nil {
		skipOutsideCI(t, "script is not installed")
	}
	if version, _ := exec.Command(script, "--version").Output(); !bytes.Contains(version, []byte("util-linux")) {
		skipOutsideCI(t, "script is not util-linux's (BSD script has no -c)")
	}
	binary := buildMailbox(t)
	rest := newFakeGmail(t)
	mcp := newFakeMCP(t)
	env := map[string]string{
		"PATH":                   scrubbedPath,
		"HOME":                   t.TempDir(),
		"TERM":                   "xterm-256color",
		"TMPDIR":                 t.TempDir(),
		"MAILBOX_CONFIG":         writeE2EConfig(t, t.TempDir(), mcpConfig),
		"MAILBOX_CACHE_DIR":      t.TempDir(),
		"MAILBOX_STATE_DIR":      t.TempDir(),
		"MAILBOX_GMAIL_MCP_URL":  mcp.server.URL,
		"MAILBOX_GMAIL_BASE_URL": rest.server.URL,
		"MCP_E2E_READ":           mcpReadToken,
		"MCP_E2E_WRITE":          mcpWriteToken,
		"MCP_E2E_SEND":           mcpSendToken,
	}
	cmd := exec.Command(script, "-qec", "stty cols 120 rows 40 && exec "+shellQuote(binary), "/dev/null")
	cmd.Env = environment(env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output synchronizedBuffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("script did not exit after cleanup")
		}
	})

	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case err := <-done:
			done <- err
			t.Fatalf("TUI exited before listing: %v; output: %s", err, output.String())
		default:
		}
		listed := false
		for _, call := range rest.recordedCalls() {
			if call.Method == http.MethodGet && call.Path == "/gmail/v1/users/me/threads" {
				listed = true
			}
		}
		if listed && strings.Contains(output.String(), "PTY smoke") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("TUI did not show REST listing; calls: %+v; output: %s", rest.recordedCalls(), output.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	select {
	case err := <-done:
		done <- err
		t.Fatalf("TUI exited after listing: %v; output: %s", err, output.String())
	default:
	}
	if strings.Contains(output.String(), "mailbox:") {
		t.Fatalf("TUI output contains mailbox error: %s", output.String())
	}
	if calls := mcp.recorded(); len(calls) != 0 {
		t.Fatalf("TUI made MCP calls: %+v", calls)
	}
	if _, err := fmt.Fprint(stdin, "q"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		done <- err
		if err != nil {
			t.Fatalf("TUI quit: %v; output: %s", err, output.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("TUI did not quit; output: %s", output.String())
	}
	calls := rest.recordedCalls()
	for _, call := range calls {
		if call.Bearer != "Bearer "+mcpReadToken {
			t.Errorf("REST call bearer = %q, call: %+v", call.Bearer, call)
		}
	}
	code, stdout, stderr := runBinary(t, env, "inbox", "--json")
	if code != 0 {
		t.Fatalf("inbox exit = %d; stdout: %s; stderr: %s", code, stdout, stderr)
	}
	requireCalls(t, mcp.recorded(), mcpStep{"search_threads", mcpReadToken})
	if after := rest.recordedCalls(); len(after) != len(calls) {
		t.Fatalf("one-shot command made REST calls: before %+v, after %+v", calls, after)
	}
	mcp.requireProtocol(t)
}
