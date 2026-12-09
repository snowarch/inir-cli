package main

import (
	"bytes"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestIPCArgs(t *testing.T) {
	for _, test := range []struct {
		args []string
		dir  string
		call []string
	}{
		{[]string{"bar", "toggle"}, "", []string{"bar", "toggle"}},
		{[]string{"-c", "/path with spaces", "--", "bar", "toggle", "literal argument"}, "/path with spaces", []string{"bar", "toggle", "literal argument"}},
		{[]string{"--config", "/other", "settings", "open"}, "/other", []string{"settings", "open"}},
	} {
		dir, call, ok := ipcArgs(test.args)
		if !ok || dir != test.dir || !reflect.DeepEqual(call, test.call) {
			t.Fatalf("%v: %q %v %v", test.args, dir, call, ok)
		}
	}
	for _, args := range [][]string{nil, {"-c"}, {"--help"}, {"bar"}, {"bar", "--help"}} {
		if _, _, ok := ipcArgs(args); ok {
			t.Fatalf("invalid call accepted: %v", args)
		}
	}
}

func TestIPCDispatchDoesNotReplayOperationFailures(t *testing.T) {
	for _, test := range []struct {
		name, script, stdout, stderr string
		code                         int
	}{
		{"operational failure", "printf 'changed\\n'; printf 'connection closed\\n' >&2; exit 47", "changed\n", "connection closed\n", 47},
		{"ambiguous delivery", "printf 'Could not reach instance abc: connection reset\\n' >&2; exit 255", "", "Could not reach instance abc: connection reset\n", 255},
		{"bad argument", "printf 'Unable to parse argument 1 as int.\\n' >&2; exit 255", "", "Unable to parse argument 1 as int.\n", 255},
		{"function absent", "printf 'Function not found.\\n' >&2; exit 255", "", "Function not found.\n", 255},
		{"partial output", "printf 'changed\\n'; printf 'Target not found.\\n' >&2; exit 255", "changed\n", "Target not found.\n", 255},
		{"nonprotocol status", "printf 'Target not found.\\n' >&2; exit 47", "", "Target not found.\n", 47},
		{"signal", "kill -TERM $$", "", "", 143},
		{"success", "printf 'result\\n'; printf 'notice\\n' >&2", "result\n", "notice\n", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			var out, stderr bytes.Buffer
			code := runTargetCommand(func() *exec.Cmd {
				calls++
				return exec.Command("sh", "-c", test.script)
			}, nil, &out, &stderr, 0)
			if calls != 1 || code != test.code || out.String() != test.stdout || stderr.String() != test.stderr {
				t.Fatalf("calls=%d code=%d stdout=%q stderr=%q", calls, code, &out, &stderr)
			}
		})
	}
}

func TestIPCRetriesOnlyConfirmedReadiness(t *testing.T) {
	for _, message := range []string{"Target not found.", "Not ready to accept queries yet."} {
		calls := 0
		var out, stderr bytes.Buffer
		code := runTargetCommand(func() *exec.Cmd {
			calls++
			if calls == 1 {
				return exec.Command("sh", "-c", "printf '%s\\n' \"$1\" >&2; exit 255", "_", message)
			}
			return exec.Command("sh", "-c", "printf 'ready\\n'")
		}, nil, &out, &stderr, 0)
		if calls != 2 || code != 0 || out.String() != "ready\n" || stderr.Len() != 0 {
			t.Fatalf("%s: calls=%d code=%d out=%q stderr=%q", message, calls, code, &out, &stderr)
		}
	}
	var out, stderr bytes.Buffer
	code := runTargetCommand(func() *exec.Cmd { return exec.Command("/nonexistent-inir-test-qs") }, nil, &out, &stderr, 0)
	if code != 1 || !strings.Contains(stderr.String(), "inir ipc:") {
		t.Fatalf("missing executable: %d %q", code, &stderr)
	}
}
