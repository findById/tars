package store

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const backupFormatVersion = 1

type BackupManifest struct {
	FormatVersion int               `json:"format_version"`
	CreatedAt     string            `json:"created_at"`
	FileCount     int               `json:"file_count"`
	TotalBytes    int64             `json:"total_bytes"`
	Checksums     map[string]string `json:"checksums"`
}

// BackupVault creates a verified, transactionally consistent .tar.gz archive containing
// a SQLite VACUUM INTO snapshot, workspace files (memory/skills/archive/sessions/SOUL/USER),
// and a SHA-256 manifest. Secrets in config.json are excluded.
func BackupVault(db *SQLiteStore, workspace, dbPath, destPath string) (BackupManifest, error) {
	if strings.TrimSpace(destPath) == "" {
		return BackupManifest{}, errors.New("backup destination path is required")
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return BackupManifest{}, fmt.Errorf("create backup dir: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "tars-backup-*")
	if err != nil {
		return BackupManifest{}, err
	}
	defer os.RemoveAll(tmpDir)

	manifest := BackupManifest{
		FormatVersion: backupFormatVersion,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		Checksums:     make(map[string]string),
	}

	tmpArchive := destPath + ".tmp"
	outFile, err := os.OpenFile(tmpArchive, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return BackupManifest{}, fmt.Errorf("create backup file: %w", err)
	}
	cleanupTmp := func() {
		_ = outFile.Close()
		_ = os.Remove(tmpArchive)
	}

	gw := gzip.NewWriter(outFile)
	tw := tar.NewWriter(gw)

	addFile := func(diskPath, archiveRel string) error {
		info, err := os.Stat(diskPath)
		if err != nil || info.IsDir() {
			return err
		}
		f, err := os.Open(diskPath)
		if err != nil {
			return err
		}
		defer f.Close()

		hdr := &tar.Header{
			Name:    filepath.ToSlash(archiveRel),
			Size:    info.Size(),
			Mode:    0o600,
			ModTime: info.ModTime(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(tw, h), f)
		if err != nil {
			return err
		}
		manifest.Checksums[hdr.Name] = hex.EncodeToString(h.Sum(nil))
		manifest.FileCount++
		manifest.TotalBytes += n
		return nil
	}

	// 1. Consistent SQLite hot snapshot.
	snapDB := filepath.Join(tmpDir, "tars.db")
	if db != nil {
		if err := db.BackupTo(snapDB); err != nil {
			cleanupTmp()
			return BackupManifest{}, fmt.Errorf("sqlite hot backup: %w", err)
		}
		if err := addFile(snapDB, "db/tars.db"); err != nil {
			cleanupTmp()
			return BackupManifest{}, err
		}
	} else if dbPath != "" {
		if _, err := os.Stat(dbPath); err == nil {
			opened, err := OpenSQLite(dbPath)
			if err != nil {
				cleanupTmp()
				return BackupManifest{}, fmt.Errorf("open db for backup: %w", err)
			}
			bErr := opened.BackupTo(snapDB)
			_ = opened.Close()
			if bErr != nil {
				cleanupTmp()
				return BackupManifest{}, fmt.Errorf("sqlite hot backup: %w", bErr)
			}
			if err := addFile(snapDB, "db/tars.db"); err != nil {
				cleanupTmp()
				return BackupManifest{}, err
			}
		}
	}

	// 2. Workspace data (excluding transient TTS wav cache and temp files).
	if workspace != "" {
		if _, err := os.Stat(workspace); err == nil {
			walkErr := filepath.WalkDir(workspace, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				rel, err := filepath.Rel(workspace, p)
				if err != nil || rel == "." {
					return nil
				}
				slashRel := filepath.ToSlash(rel)
				if d.IsDir() {
					if slashRel == "tts" || strings.HasPrefix(d.Name(), ".") {
						return filepath.SkipDir
					}
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 || strings.HasPrefix(d.Name(), ".") || strings.HasSuffix(d.Name(), ".tmp") || strings.HasSuffix(d.Name(), ".part") {
					return nil
				}
				return addFile(p, filepath.ToSlash(filepath.Join("workspace", rel)))
			})
			if walkErr != nil {
				cleanupTmp()
				return BackupManifest{}, fmt.Errorf("walk workspace: %w", walkErr)
			}
		}
	}

	// 3. Write manifest.json as integrity footer.
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		cleanupTmp()
		return BackupManifest{}, err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:    "manifest.json",
		Size:    int64(len(manifestBytes)),
		Mode:    0o600,
		ModTime: time.Now().UTC(),
	}); err != nil {
		cleanupTmp()
		return BackupManifest{}, err
	}
	if _, err := tw.Write(manifestBytes); err != nil {
		cleanupTmp()
		return BackupManifest{}, err
	}
	if err := tw.Close(); err != nil {
		cleanupTmp()
		return BackupManifest{}, err
	}
	if err := gw.Close(); err != nil {
		cleanupTmp()
		return BackupManifest{}, err
	}
	if err := outFile.Sync(); err != nil {
		cleanupTmp()
		return BackupManifest{}, err
	}
	if err := outFile.Close(); err != nil {
		_ = os.Remove(tmpArchive)
		return BackupManifest{}, err
	}
	if err := os.Rename(tmpArchive, destPath); err != nil {
		_ = os.Remove(tmpArchive)
		return BackupManifest{}, err
	}
	return manifest, nil
}

// RestoreVault verifies SHA-256 checksums and tar path safety before restoring DB and workspace files.
func RestoreVault(archivePath, targetWorkspace, targetDBPath string) (BackupManifest, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return BackupManifest{}, fmt.Errorf("open backup archive: %w", err)
	}
	defer f.Close()

	gr, err := gzip.NewReader(f)
	if err != nil {
		return BackupManifest{}, fmt.Errorf("invalid gzip backup: %w", err)
	}
	defer gr.Close()

	stageDir, err := os.MkdirTemp("", "tars-restore-*")
	if err != nil {
		return BackupManifest{}, err
	}
	defer os.RemoveAll(stageDir)

	tr := tar.NewReader(gr)
	actualHashes := make(map[string]string)
	var manifest BackupManifest
	hasManifest := false

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return BackupManifest{}, fmt.Errorf("read tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			return BackupManifest{}, fmt.Errorf("unsupported non-regular tar entry %q (symlinks/devices forbidden)", hdr.Name)
		}
		cleanRel, err := sanitizeArchiveRel(hdr.Name)
		if err != nil {
			return BackupManifest{}, err
		}
		if cleanRel == "manifest.json" {
			raw, err := io.ReadAll(io.LimitReader(tr, 4<<20))
			if err != nil {
				return BackupManifest{}, err
			}
			if err := json.Unmarshal(raw, &manifest); err != nil {
				return BackupManifest{}, fmt.Errorf("invalid manifest.json: %w", err)
			}
			hasManifest = true
			continue
		}

		dst := filepath.Join(stageDir, filepath.FromSlash(cleanRel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return BackupManifest{}, err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return BackupManifest{}, err
		}
		h := sha256.New()
		_, cpErr := io.Copy(io.MultiWriter(out, h), tr)
		closeErr := out.Close()
		if cpErr != nil {
			return BackupManifest{}, cpErr
		}
		if closeErr != nil {
			return BackupManifest{}, closeErr
		}
		actualHashes[cleanRel] = hex.EncodeToString(h.Sum(nil))
	}

	if !hasManifest {
		return BackupManifest{}, errors.New("backup archive missing manifest.json (refusing unverified restore)")
	}
	for name, expected := range manifest.Checksums {
		got, ok := actualHashes[name]
		if !ok {
			return BackupManifest{}, fmt.Errorf("backup integrity error: missing file %q", name)
		}
		if got != expected {
			return BackupManifest{}, fmt.Errorf("backup integrity error: checksum mismatch for %q", name)
		}
	}

	// Verified! Commit DB and workspace files cleanly.
	stagedDB := filepath.Join(stageDir, "db", "tars.db")
	if targetDBPath != "" {
		if _, err := os.Stat(stagedDB); err == nil {
			if err := os.MkdirAll(filepath.Dir(targetDBPath), 0o755); err != nil {
				return BackupManifest{}, err
			}
			if _, err := os.Stat(targetDBPath); err == nil {
				_ = copyDiskFile(targetDBPath, targetDBPath+".pre-restore.bak")
			}
			_ = os.Remove(targetDBPath + "-wal")
			_ = os.Remove(targetDBPath + "-shm")
			if err := copyDiskFile(stagedDB, targetDBPath); err != nil {
				return BackupManifest{}, fmt.Errorf("restore db: %w", err)
			}
		}
	}

	stagedWS := filepath.Join(stageDir, "workspace")
	if targetWorkspace != "" {
		if _, err := os.Stat(stagedWS); err == nil {
			if err := os.MkdirAll(targetWorkspace, 0o755); err != nil {
				return BackupManifest{}, err
			}
			if err := filepath.WalkDir(stagedWS, func(p string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				rel, err := filepath.Rel(stagedWS, p)
				if err != nil {
					return err
				}
				dst := filepath.Join(targetWorkspace, rel)
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return err
				}
				return copyDiskFile(p, dst)
			}); err != nil {
				return BackupManifest{}, fmt.Errorf("restore workspace: %w", err)
			}
		}
	}

	return manifest, nil
}

func sanitizeArchiveRel(name string) (string, error) {
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) {
		return "", fmt.Errorf("archive entry %q must be relative", name)
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(name)))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("archive entry %q escapes target directory", name)
	}
	return clean, nil
}

func copyDiskFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
