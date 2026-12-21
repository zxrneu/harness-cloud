package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveDefaultRepoRoot(t *testing.T) {
	t.Run("prefers initialized submodule over sibling", func(t *testing.T) {
		base := t.TempDir()
		cloudRoot := filepath.Join(base, "dsh-cloud")
		submodule := filepath.Join(cloudRoot, "third_party", "deepseek-harness")
		sibling := filepath.Join(base, "deepseek-harness")
		for _, dir := range []string{submodule, sibling} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := resolveDefaultRepoRoot(cloudRoot); got != submodule {
			t.Fatalf("got %q, want %q", got, submodule)
		}
	})

	t.Run("falls back to sibling when submodule is empty", func(t *testing.T) {
		base := t.TempDir()
		cloudRoot := filepath.Join(base, "dsh-cloud")
		submodule := filepath.Join(cloudRoot, "third_party", "deepseek-harness")
		sibling := filepath.Join(base, "deepseek-harness")
		if err := os.MkdirAll(submodule, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(sibling, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sibling, "package.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := resolveDefaultRepoRoot(cloudRoot); got != sibling {
			t.Fatalf("got %q, want %q", got, sibling)
		}
	})

	t.Run("defaults to submodule path when neither exists", func(t *testing.T) {
		base := t.TempDir()
		cloudRoot := filepath.Join(base, "dsh-cloud")
		want := filepath.Join(cloudRoot, "third_party", "deepseek-harness")
		if got := resolveDefaultRepoRoot(cloudRoot); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}
