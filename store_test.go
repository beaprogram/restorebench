package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotDedupAndRecovery(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "src")
	if err := os.MkdirAll(filepath.Join(source, "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("frozen output\n"), 90000)
	if err := os.WriteFile(filepath.Join(source, "one"), data, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "two"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := openStore(filepath.Join(root, "vault"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.db.Close() })
	ctx := context.Background()
	first, err := store.backup(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if first.SourceBytes != int64(2*len(data)) || first.NewBytes != int64(len(data)) || first.Reused != 2 {
		t.Fatalf("unexpected dedup result %+v", first)
	}
	replay, err := store.backup(ctx, source)
	if err != nil || replay.ID != first.ID || replay.NewBytes != 0 {
		t.Fatalf("unexpected replay %+v %v", replay, err)
	}
	items, err := store.snapshots(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("unexpected catalog %+v %v", items, err)
	}
	out := filepath.Join(root, "restore")
	if err := store.restore(ctx, first.ID, out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(out, "one"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("restored file did not match")
	}
	if info, err := os.Stat(filepath.Join(out, "empty")); err != nil || !info.IsDir() {
		t.Fatal("empty directory was not restored")
	}
	if err := store.restore(ctx, first.ID, out); err == nil {
		t.Fatal("restore accepted an existing destination")
	}
	entries, err := store.get(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	path, err := store.chunkPath(entries[1].Chunks[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("corruption"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.verify(ctx, first.ID); err == nil {
		t.Fatal("corrupt chunk was accepted")
	}
	bad := filepath.Join(root, "unpublished")
	if err := store.restore(ctx, first.ID, bad); err == nil {
		t.Fatal("restore accepted corrupted bytes")
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Fatal("corrupt restore left a visible destination")
	}
}

func TestCancellationLeavesCatalogWithoutPartialSnapshot(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := openStore(filepath.Join(root, "vault"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.backup(ctx, source); err == nil {
		t.Fatal("expected cancellation")
	}
	items, err := store.snapshots(context.Background())
	if err != nil || len(items) != 0 {
		t.Fatalf("partial snapshot leaked %+v %v", items, err)
	}
}
