package store

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func TestBackupAndRestoreVaultIntegrity(t *testing.T) {
	srcWS := t.TempDir()
	srcDBPath := filepath.Join(t.TempDir(), "tars.db")
	db, err := OpenSQLite(srcDBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.AddTodo("检查证书续签日期"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertKnowledgeDoc(KnowledgeDoc{
		Title: "release_notes.md", ArchivePath: "archive/2026-12/release_notes.md", DocType: "text", DocHash: "h1", Summary: "版本发布说明",
	}, []DocChunk{{ChunkIndex: 1, Locator: "part 1", Content: "本版本支持在线一致性热备。"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcWS, "archive", "2026-12"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, "archive", "2026-12", "release_notes.md"), []byte("本版本支持在线一致性热备。"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, "SOUL.md"), []byte("# TARS"), 0o644); err != nil {
		t.Fatal(err)
	}

	archivePath := filepath.Join(t.TempDir(), "tars-backup.tar.gz")
	manifest, err := BackupVault(db, srcWS, srcDBPath, archivePath)
	if err != nil {
		t.Fatalf("backup failed: %v", err)
	}
	if manifest.FileCount < 3 || manifest.Checksums["db/tars.db"] == "" {
		t.Fatalf("unexpected backup manifest: %+v", manifest)
	}

	// Restore into a brand-new location and verify DB + workspace fidelity.
	dstWS := t.TempDir()
	dstDBPath := filepath.Join(t.TempDir(), "restored.db")
	if _, err := RestoreVault(archivePath, dstWS, dstDBPath); err != nil {
		t.Fatalf("restore failed: %v", err)
	}

	restoredDB, err := OpenSQLite(dstDBPath)
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer restoredDB.Close()

	todos, err := restoredDB.ListTodos(true)
	if err != nil || len(todos) != 1 || todos[0].Text != "检查证书续签日期" {
		t.Fatalf("restored todos mismatch: %+v (err=%v)", todos, err)
	}
	hits, err := restoredDB.SearchKnowledge("一致性热备", 5)
	if err != nil || len(hits) != 1 {
		t.Fatalf("restored knowledge search mismatch: %+v (err=%v)", hits, err)
	}
	raw, err := os.ReadFile(filepath.Join(dstWS, "archive", "2026-12", "release_notes.md"))
	if err != nil || string(raw) != "本版本支持在线一致性热备。" {
		t.Fatalf("restored archive file mismatch: %q (err=%v)", string(raw), err)
	}
}

func TestRestoreRejectsPathTraversalAndMissingManifest(t *testing.T) {
	badArchive := filepath.Join(t.TempDir(), "evil.tar.gz")
	f, err := os.Create(badArchive)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	payload := []byte("pwned")
	_ = tw.WriteHeader(&tar.Header{Name: "../../etc/evil", Size: int64(len(payload)), Mode: 0o600})
	_, _ = tw.Write(payload)
	_ = tw.Close()
	_ = gw.Close()
	_ = f.Close()

	if _, err := RestoreVault(badArchive, t.TempDir(), filepath.Join(t.TempDir(), "db.sqlite")); err == nil {
		t.Fatal("expected RestoreVault to reject path traversal archive")
	}
}
