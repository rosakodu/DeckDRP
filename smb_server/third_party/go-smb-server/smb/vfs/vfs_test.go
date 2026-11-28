package vfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestLocalBackendConfinesFileOperations(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "sample"), []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	backend, err := NewLocalBackend(root)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	ctx := context.Background()
	for _, name := range []string{"link/sample", "/sample", "../sample"} {
		handle, err := backend.Open(ctx, OpenOptions{Path: name, Disposition: DispositionOpen})
		if err == nil {
			handle.Close(ctx)
			t.Errorf("unexpectedly opened %s", name)
		}
	}
	if err := backend.Remove(ctx, "."); err == nil {
		t.Fatal("removed the share root")
	}
}

func TestRenameAndRemovePreserveData(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file", "sub/conflict"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	backend, err := NewLocalBackend(root)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	ctx := context.Background()
	handle, err := backend.Open(ctx, OpenOptions{Path: "file", Disposition: DispositionOpen})
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close(ctx)
	renamer := handle.(Renamer)
	if err := renamer.Rename(ctx, "sub\\conflict", false); !os.IsExist(err) {
		t.Fatalf("expected a conflict, got %v", err)
	}
	if err := renamer.Rename(ctx, "sub\\moved", false); err != nil {
		t.Fatal(err)
	}
	if err := backend.Remove(ctx, "sub"); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("expected a nonempty directory error, got %v", err)
	}
	data, err := os.ReadFile(filepath.Join(sub, "moved"))
	if err != nil || string(data) != "file" {
		t.Fatalf("file lost during move: %q, %v", data, err)
	}
}
