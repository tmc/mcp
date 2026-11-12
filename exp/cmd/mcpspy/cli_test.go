package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// mcpspyBin is the path of the mcpspy binary under test, built by TestMain.
var mcpspyBin string

// TestMain builds mcpspy once for all tests, so that no test deadline covers
// a compile and every test runs the current source.
func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "mcpspy-test-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	mcpspyBin = filepath.Join(dir, "mcpspy")
	if out, err := exec.Command("go", "build", "-o", mcpspyBin, ".").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build mcpspy: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

func TestOpenRequiresListen(t *testing.T) {
	cmd := exec.Command(mcpspyBin, "-open")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("expected command to fail")
	}
	if !strings.Contains(string(out), "-open requires -l") {
		t.Fatalf("output=%q", string(out))
	}
}

func TestListenKeepsRecording(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	recording := filepath.Join(tmp, "out.mcp")
	specPath := filepath.Join(homeDir, ".mcpspy", "specs", "cat.mcpspec")
	cmd := exec.Command(mcpspyBin, "-l", "-http", "127.0.0.1:0", "-f", recording, "--", "cat")
	cmd.Stdin = strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"echo\",\"arguments\":{\"message\":\"ping\"}}}\n")
	cmd.Env = append(os.Environ(), "HOME="+homeDir)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("run mcpspy: %v\nstderr:\n%s", err, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "\"tools/call\"") {
		t.Fatalf("stdout=%q", got)
	}
	data, err := os.ReadFile(recording)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "mcp-recv") || !strings.Contains(text, "mcp-send") {
		t.Fatalf("recording=%q", text)
	}
	specData, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(specData), "\"echo\"") {
		t.Fatalf("spec=%q", string(specData))
	}
	if !strings.Contains(stderr.String(), "http://127.0.0.1:") {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestSignalStartsUI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals differ on windows")
	}
	recording := filepath.Join(t.TempDir(), "out.mcp")
	cmd := exec.Command(mcpspyBin, "-f", recording, "--", "cat")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	time.Sleep(time.Second)
	if err := cmd.Process.Signal(syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := io.WriteString(stdin, "{\"method\":\"ping\"}\n"); err != nil {
		t.Fatalf("write stdin: %v\nstderr:\n%s", err, stderr.String())
	}
	_ = stdin.Close()

	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait mcpspy: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "http://127.0.0.1:") {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "{\"method\":\"ping\"}") {
		t.Fatalf("stdout=%q", stdout.String())
	}
}

// TestExitsWhenServerExits checks that mcpspy does not outlive the server it
// supervises. A client commonly holds its end of the stdin pipe open after the
// server has exited; mcpspy must still terminate rather than linger forever.
func TestExitsWhenServerExits(t *testing.T) {
	tmp := t.TempDir()
	cmd := exec.Command(mcpspyBin, "-f", filepath.Join(tmp, "out.mcp"), "--", "true")
	cmd.Env = append(os.Environ(), "HOME="+filepath.Join(tmp, "home"))
	// An stdin that never reaches EOF, standing in for a live client.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("mcpspy did not exit after the server exited")
	}
}
