package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const chunkSize = 1 << 20

type Store struct {
	db   *sql.DB
	root string
}

type Entry struct {
	Path   string   `json:"path"`
	Mode   uint32   `json:"mode"`
	Dir    bool     `json:"directory,omitempty"`
	Size   int64    `json:"size,omitempty"`
	Hash   string   `json:"sha256,omitempty"`
	Chunks []string `json:"chunks,omitempty"`
}

type Result struct {
	ID          string `json:"id"`
	Files       int    `json:"files"`
	SourceBytes int64  `json:"source_bytes"`
	NewBytes    int64  `json:"new_bytes"`
	Reused      int    `json:"chunks_reused"`
}

type Snapshot struct {
	ID        string `json:"id"`
	CreatedAt string `json:"created_at"`
	Files     int    `json:"files"`
	Bytes     int64  `json:"source_bytes"`
}

func openStore(root string) (*Store, error) {
	root, err := canonical(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(root, "objects"), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "catalog.db"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	settings := []string{
		"PRAGMA busy_timeout = 10000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = FULL",
		`CREATE TABLE IF NOT EXISTS snapshots (
			id TEXT PRIMARY KEY, created_at TEXT NOT NULL, files INTEGER NOT NULL,
			source_bytes INTEGER NOT NULL, manifest BLOB NOT NULL
		)`,
	}
	for _, statement := range settings {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Store{db, root}, nil
}

func canonical(name string) (string, error) {
	absolute, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	parent, err := canonical(filepath.Dir(absolute))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(absolute)), nil
}

func inside(root, name string) bool {
	relative, err := filepath.Rel(root, name)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func digest(blob []byte) string {
	hash := sha256.Sum256(blob)
	return hex.EncodeToString(hash[:])
}

func syncDir(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func (s *Store) chunkPath(id string) (string, error) {
	decoded, err := hex.DecodeString(id)
	if err != nil || len(decoded) != sha256.Size || id != strings.ToLower(id) {
		return "", fmt.Errorf("invalid chunk ID %q", id)
	}
	return filepath.Join(s.root, "objects", id[:2], id), nil
}

func readChunk(path, expected string) ([]byte, error) {
	in, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	blob, err := io.ReadAll(io.LimitReader(in, chunkSize+1))
	if err != nil {
		return nil, err
	}
	if len(blob) > chunkSize || digest(blob) != expected {
		return nil, fmt.Errorf("corrupt chunk %s", expected)
	}
	return blob, nil
}

func (s *Store) storeChunk(id string, blob []byte) (bool, error) {
	path, err := s.chunkPath(id)
	if err != nil {
		return false, err
	}
	if _, err := readChunk(path, id); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return false, err
	}
	temporary, err := os.CreateTemp(directory, ".writing-")
	if err != nil {
		return false, err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(blob); err != nil {
		temporary.Close()
		return false, err
	}
	err = temporary.Sync()
	closeErr := temporary.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return false, err
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return false, err
	}
	if err := syncDir(directory); err != nil {
		return false, err
	}
	return false, syncDir(filepath.Dir(directory))
}

func (s *Store) backup(ctx context.Context, source string) (Result, error) {
	var result Result
	root, err := canonical(source)
	if err != nil {
		return result, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return result, err
	}
	if !info.IsDir() {
		return result, fmt.Errorf("source must be a directory")
	}
	if inside(root, s.root) || inside(s.root, root) {
		return result, fmt.Errorf("source and repository must be separate directory trees")
	}
	entries := make([]Entry, 0)
	buffer := make([]byte, chunkSize)
	err = filepath.WalkDir(root, func(path string, node fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == root {
			return nil
		}
		info, err := node.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entry := Entry{Path: filepath.ToSlash(relative), Mode: uint32(info.Mode().Perm()), Dir: node.IsDir()}
		if !entry.Dir {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("unsupported source entry %q", entry.Path)
			}
			if err := s.backupFile(ctx, path, info, &entry, buffer, &result); err != nil {
				return err
			}
			result.Files++
			result.SourceBytes += entry.Size
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return result, err
	}
	manifest, err := json.Marshal(entries)
	if err != nil {
		return result, err
	}
	result.ID = digest(manifest)
	_, err = s.db.ExecContext(ctx, `INSERT INTO snapshots(id, created_at, files, source_bytes, manifest)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
		result.ID, time.Now().UTC().Format(time.RFC3339Nano), result.Files, result.SourceBytes, manifest)
	return result, err
}

func (s *Store) backupFile(ctx context.Context, path string, before fs.FileInfo, entry *Entry, buffer []byte, result *Result) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, opened) || !opened.Mode().IsRegular() {
		return fmt.Errorf("source changed while opening %q", entry.Path)
	}
	hash := sha256.New()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		size, err := io.ReadFull(in, buffer)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if size > 0 {
			data := buffer[:size]
			hash.Write(data)
			id := digest(data)
			reused, storeErr := s.storeChunk(id, data)
			if storeErr != nil {
				return storeErr
			}
			if reused {
				result.Reused++
			} else {
				result.NewBytes += int64(size)
			}
			entry.Size += int64(size)
			entry.Chunks = append(entry.Chunks, id)
		}
		if err != nil {
			break
		}
	}
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() ||
		!before.ModTime().Equal(after.ModTime()) || entry.Size != before.Size() {
		return fmt.Errorf("source changed during backup %q", entry.Path)
	}
	entry.Hash = hex.EncodeToString(hash.Sum(nil))
	return nil
}

func (s *Store) snapshots(ctx context.Context) ([]Snapshot, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, created_at, files, source_bytes FROM snapshots ORDER BY created_at DESC, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snapshots := make([]Snapshot, 0)
	for rows.Next() {
		var snapshot Snapshot
		if err := rows.Scan(&snapshot.ID, &snapshot.CreatedAt, &snapshot.Files, &snapshot.Bytes); err != nil {
			return nil, err
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, rows.Err()
}

func (s *Store) get(ctx context.Context, id string) ([]Entry, error) {
	var manifest []byte
	err := s.db.QueryRowContext(ctx, "SELECT manifest FROM snapshots WHERE id = ?", id).Scan(&manifest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("snapshot %q does not exist", id)
	}
	if err != nil {
		return nil, err
	}
	if digest(manifest) != id {
		return nil, fmt.Errorf("corrupt manifest for snapshot %q", id)
	}
	var entries []Entry
	err = json.Unmarshal(manifest, &entries)
	return entries, err
}

func (s *Store) verifyFile(ctx context.Context, file Entry, output io.Writer) error {
	hash := sha256.New()
	writer := io.MultiWriter(hash, output)
	var size int64
	for _, id := range file.Chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		path, err := s.chunkPath(id)
		if err != nil {
			return err
		}
		blob, err := readChunk(path, id)
		if err != nil {
			return fmt.Errorf("%s: %w", file.Path, err)
		}
		if _, err := writer.Write(blob); err != nil {
			return err
		}
		size += int64(len(blob))
	}
	if size != file.Size || hex.EncodeToString(hash.Sum(nil)) != file.Hash {
		return fmt.Errorf("file digest mismatch for %q", file.Path)
	}
	return nil
}

func (s *Store) verify(ctx context.Context, id string) error {
	entries, err := s.get(ctx, id)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Dir {
			if err := s.verifyFile(ctx, entry, io.Discard); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) restore(ctx context.Context, id, destination string) error {
	entries, err := s.get(ctx, id)
	if err != nil {
		return err
	}
	absolute, err := canonical(destination)
	if err != nil {
		return err
	}
	if inside(s.root, absolute) {
		return fmt.Errorf("restore destination must be outside the repository")
	}
	if err := mustBeAbsent(absolute); err != nil {
		return err
	}
	parent := filepath.Dir(absolute)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".restorebench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	for _, entry := range entries {
		relative := filepath.FromSlash(entry.Path)
		if !filepath.IsLocal(relative) || relative == "." {
			return fmt.Errorf("unsafe path in manifest: %q", entry.Path)
		}
		path := filepath.Join(staging, relative)
		if entry.Dir {
			if err := os.Mkdir(path, 0o700); err != nil {
				return err
			}
			continue
		}
		output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		verifyErr := s.verifyFile(ctx, entry, output)
		if verifyErr == nil {
			verifyErr = output.Chmod(fs.FileMode(entry.Mode & 0o777))
		}
		if err := errors.Join(verifyErr, output.Close()); err != nil {
			return err
		}
	}
	for index := len(entries) - 1; index >= 0; index-- {
		entry := entries[index]
		if entry.Dir {
			if err := os.Chmod(filepath.Join(staging, filepath.FromSlash(entry.Path)), fs.FileMode(entry.Mode&0o777)); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := mustBeAbsent(absolute); err != nil {
		return err
	}
	return publishDirectory(staging, absolute)
}

func mustBeAbsent(path string) error {
	_, err := os.Lstat(path)
	if err == nil {
		return fmt.Errorf("destination already exists: %s", path)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
