package main

import (
	"bytes"
	"fmt"
	"os"
	"testing"

	"rsc.io/script"
	"rsc.io/script/scripttest"
)

func TestScript(t *testing.T) {
	engine := script.NewEngine()
	engine.Cmds["feedback"] = script.Command(script.CmdUsage{Args: "stdin-file [args...]"}, func(s *script.State, args ...string) (script.WaitFunc, error) {
		if len(args) < 1 {
			return nil, script.ErrUsage
		}
		input, err := os.ReadFile(s.Path(args[0]))
		if err != nil {
			return nil, err
		}
		return func(*script.State) (string, string, error) {
			var stdout, stderr bytes.Buffer
			err := run(args[1:], bytes.NewReader(input), &stdout, &stderr)
			if err != nil {
				fmt.Fprintln(&stderr, err)
			}
			return stdout.String(), stderr.String(), err
		}, nil
	})
	scripttest.Test(t, t.Context(), engine, []string{}, "testdata/*.txt")
}
