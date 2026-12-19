//go:build windows

package daemon

import (
	"encoding/xml"
	"strings"
	"testing"
)

func TestTaskXML_HidesDirectDaemonAction(t *testing.T) {
	manager := ServiceManager{
		exePath:    `C:\Program Files\Open & Usage\openusage.exe`,
		socketPath: `C:\Open & Usage\state\telemetry.sock`,
	}
	definition, err := manager.taskXML()
	if err != nil {
		t.Fatal(err)
	}

	// The XML declaration describes the UTF-16 file written by Install.
	_, body, ok := strings.Cut(definition, "?>")
	if !ok {
		t.Fatal("task XML declaration is missing")
	}
	var task struct {
		Version string `xml:"version,attr"`
		Action  struct {
			Command       string
			Arguments     string
			HideAppWindow bool
		} `xml:"Actions>Exec"`
		RestartInterval string `xml:"Settings>RestartOnFailure>Interval"`
		RestartCount    int    `xml:"Settings>RestartOnFailure>Count"`
	}
	if err := xml.Unmarshal([]byte(body), &task); err != nil {
		t.Fatal(err)
	}
	if task.Version != "1.6" || !task.Action.HideAppWindow {
		t.Errorf("task schema = %q, HideAppWindow = %t, want 1.6 and true", task.Version, task.Action.HideAppWindow)
	}
	if task.Action.Command != manager.exePath {
		t.Errorf("task command = %q, want %q", task.Action.Command, manager.exePath)
	}
	wantArguments := `telemetry daemon run --socket-path "C:\Open & Usage\state\telemetry.sock"`
	if task.Action.Arguments != wantArguments {
		t.Errorf("task arguments = %q, want %q", task.Action.Arguments, wantArguments)
	}
	if task.RestartInterval != "PT1M" || task.RestartCount != 999 {
		t.Errorf("restart policy = (%q, %d), want PT1M and 999", task.RestartInterval, task.RestartCount)
	}
}
