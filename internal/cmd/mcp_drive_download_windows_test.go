package cmd

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestMCPDriveDownloadWindowsRefusesBeforeWork(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	// No store or executable: attempting reservation or child work would fail
	// before it could produce the required platform refusal.
	result := mcpRunDownloadTool(context.Background(), mcpRunOptions{})
	if !result.IsError || len(result.Content) != 1 {
		t.Fatalf("download must refuse before work: %#v", result)
	}
	content := result.Content[0]
	encoded, err := json.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "unavailable on Windows") {
		t.Fatal("missing Windows refusal")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("platform refusal created an artifact: entries=%d error=%v", len(entries), err)
	}
}
