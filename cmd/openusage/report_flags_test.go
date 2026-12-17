package main

import (
	"io"
	"strings"
	"testing"
)

func TestWeeklyRejectsInvalidWeekStart(t *testing.T) {
	for _, cmd := range newReportCommands() {
		if cmd.Name() != "weekly" {
			continue
		}
		// The malformed date ensures the test never collects usage, even if
		// the command fails to reject the invalid week boundary first.
		cmd.SetArgs([]string{"--week-start", "satuday", "--since", "invalid-date"})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), `invalid --week-start "satuday": want monday or sunday`) {
			t.Fatalf("weekly returned %v, want an error identifying the invalid week start", err)
		}
		return
	}
	t.Fatal("weekly command not found")
}
