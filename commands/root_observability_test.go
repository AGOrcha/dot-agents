package commands

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A dry run that loses its flag on the way to the subcommand uploads for real,
// so this goes through the root command's own flag parsing.
func TestRootObservabilitySyncHonorsGlobalFlags(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()

	project := t.TempDir()
	manifest := `{"version":1,"project":"demo","repo_id":"github.com/example/demo","observability":{"enabled":true,"endpoint":"` + server.URL + `"}}`
	if err := os.WriteFile(filepath.Join(project, ".agentsrc.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(project, ".agents", "active", "iteration-log")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	record := "schema_version: 2\niteration: 1\ndate: \"2026-07-18\"\nplan_id: plan-a\ntask_id: task-a\n"
	if err := os.WriteFile(filepath.Join(logs, "iter-1.yaml"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	t.Setenv("DA_OBS_TEST_JWT", "fixture") // lets a real sync reach the loopback server
	prev := Flags
	t.Cleanup(func() { Flags = prev })

	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		root := NewRootCommand()
		root.SetOut(&out)
		root.SetArgs(append([]string{"observability", "sync", "--full", "--dry-run"}, args...))
		if err := root.Execute(); err != nil {
			t.Fatalf("sync %v: %v", args, err)
		}
		return out.String()
	}

	if got := run(); !strings.Contains(got, "nothing sent") || !strings.Contains(got, "history=1") {
		t.Errorf("output = %q, want a preview of 1 history event", got)
	}
	var report struct {
		DryRun  bool `json:"dry_run"`
		History int  `json:"history"`
	}
	if err := json.Unmarshal([]byte(run("--json")), &report); err != nil {
		t.Fatal(err)
	}
	if !report.DryRun || report.History != 1 {
		t.Errorf("JSON report = %+v, want a dry run of 1 history event", report)
	}
	if requests != 0 {
		t.Errorf("dry run sent %d requests", requests)
	}
}
