//go:build !windows

package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMCPArtifactRelativeTMPDIR(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("TMPDIR", "./tmp")
	if err := os.Mkdir("tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	store := &mcpArtifactStore{}
	defer store.close()
	dir, err := store.reserve()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(dir) || filepath.Dir(dir) != filepath.Join(root, "tmp") {
		t.Fatalf("artifact path %q must be absolute under the selected temporary directory", dir)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("private artifact directory: info=%v error=%v", info, err)
	}
}
