package main

import (
	"strings"
	"testing"

	"github.com/dire-states/filharmony-common/assembly"
	"github.com/dire-states/filharmony-common/control"
)

// What fhctl asks before it runs a tool.
func TestQuestion(t *testing.T) {
	tools := []assembly.Tool{
		{Name: "sector_list", Kind: control.Read},
		{Name: "sector_run", Kind: control.Local},
		{Name: "sector_remove", Kind: control.Local, Destructive: true},
		{Name: "miner_withdraw", Kind: control.Spends},
	}
	for name, want := range map[string]string{
		"sector_list":    "",
		"sector_run":     "",
		"sector_remove":  "deletes files",
		"miner_withdraw": "spends FIL",
		"sector_gone":    "could not be looked up", // unknown: assume the worst
	} {
		got := question(tools, name)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q", name, got)
		}
	}
}
