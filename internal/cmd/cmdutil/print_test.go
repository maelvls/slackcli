package cmdutil

import "testing"

func TestFirstOf(t *testing.T) {
	if got := FirstOf([]string{"U1", "U2"}, 2); got != "U1, U2" {
		t.Errorf("got %q", got)
	}
	if got := FirstOf([]string{"U1", "U2", "U3"}, 2); got != "U1, U2 and 1 more" {
		t.Errorf("got %q", got)
	}
}
