package session

import "testing"

func TestEnvironmentDelta(t *testing.T) {
	before := Env{"UNCHANGED": "private", "DELETE": "old", "EMPTY": "old", "CHANGED": "before"}
	after := Env{"UNCHANGED": "private", "EMPTY": "", "CHANGED": "a=\n'\"`$(false)", "mesa_glthread": "false"}
	want := "CHANGED=a=\n'\"`$(false)\x00DELETE\x00EMPTY=\x00mesa_glthread=false\x00\x00"
	got, err := environmentDelta(before, after)
	if err != nil || got != want {
		t.Fatalf("delta: %q, %v", got, err)
	}
	got, err = environmentDelta(before, before)
	if err != nil || got != "\x00" {
		t.Fatalf("empty delta: %q, %v", got, err)
	}
	for _, invalid := range []Env{{"bad=name": "value"}, {"X": "bad\x00value"}, {"bad-name": "value"}} {
		if _, err := environmentDelta(nil, invalid); err == nil {
			t.Fatalf("accepted invalid environment: %v", invalid)
		}
	}
}
