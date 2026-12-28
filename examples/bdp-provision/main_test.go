package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRejectBeforeCreation(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	catalog := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(catalog, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("0", 64)
	for _, args := range [][]string{
		nil, {dir, "3306", catalog}, {dir, "3306", catalog, digest, "extra"},
		{dir, "3306", catalog, digest}, {dir, "3306", "relative", digest},
		{dir, "0", catalog, digest}, {dir, "65536", catalog, digest},
		{dir, "127.0.0.1:3306", catalog, digest}, {dir, "+1", catalog, digest},
	} {
		if epoch, err := run(t.Context(), args); err == nil || epoch != "" {
			t.Fatal("expected refusal without epoch", args)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("invalid provision changed directory", entries, err)
	}
}
