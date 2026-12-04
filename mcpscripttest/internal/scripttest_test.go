package internal

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"rsc.io/script"
)

func TestExecCmdLargeStderr(t *testing.T) {
	wantStderr := strings.Repeat("x", 2<<20)
	const wantStdout = "done\n"
	if os.Args[len(os.Args)-1] == "large-stderr-child" {
		if _, err := os.Stderr.WriteString(wantStderr); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stdout.WriteString(wantStdout); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		run  func(*script.State, ...string) (script.WaitFunc, error)
	}{
		{"sync", execCmd(exe)},
		{"async", execCmdAsync(exe)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			s, err := script.NewState(ctx, t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			wait, err := tt.run(s, "-test.run=^TestExecCmdLargeStderr$", "--", "large-stderr-child")
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr, err := wait(s)
			if err != nil {
				t.Fatalf("wait: %v (read %d stderr bytes)", err, len(stderr))
			}
			if stdout != wantStdout {
				t.Errorf("stdout = %q, want %q", stdout, wantStdout)
			}
			if stderr != wantStderr {
				t.Errorf("stderr differs from expected payload (got %d bytes, want %d)", len(stderr), len(wantStderr))
			}
		})
	}
}
