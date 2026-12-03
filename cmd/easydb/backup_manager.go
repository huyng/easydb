package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// BackupManager handles creating, listing, restoring, and deleting backups.
type BackupManager struct {
	cfg *Config
	dbm *DBManager
	st  StorageBackend
}

func newBackupManager(cfg *Config, dbm *DBManager) (*BackupManager, error) {
	var (
		st  StorageBackend
		err error
	)
	if cfg.BackupS3Bucket != "" {
		st, err = newS3Storage(cfg)
	} else {
		st, err = newLocalStorage(cfg.BackupDir)
	}
	if err != nil {
		return nil, err
	}
	return &BackupManager{cfg: cfg, dbm: dbm, st: st}, nil
}

// CreateBackup creates a backup of the named database using VACUUM INTO.
func (b *BackupManager) CreateBackup(dbName string) (*BackupMeta, error) {
	path, err := b.dbm.getPath(dbName)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, &httpError{http.StatusNotFound, "database file not found: " + path}
	}

	filename := backupFilename(dbName)

	// VACUUM INTO requires a local path, so always write to a temp file first,
	// then hand it to the storage backend (which may upload it to S3).
	tmp, err := os.CreateTemp("", "easydb-backup-*.db")
	if err != nil {
		return nil, fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	db, err := b.dbm.openDB(dbName)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec("VACUUM INTO ?", tmpPath); err != nil {
		return nil, fmt.Errorf("vacuum into: %w", err)
	}

	size, err := b.st.Put(filename, tmpPath)
	if err != nil {
		return nil, fmt.Errorf("store backup: %w", err)
	}

	b.rotateBackups(dbName)
	return &BackupMeta{
		Filename:  filename,
		SizeBytes: size,
		CreatedAt: createdAtFromFilename(filename),
	}, nil
}

// ListBackups returns all backups for a database, newest first.
func (b *BackupManager) ListBackups(dbName string) ([]BackupMeta, error) {
	return b.st.List(dbName + "_")
}

// StreamBackup writes a backup file to w. Returns 400 for invalid filenames
// and 404 if the backup does not exist.
func (b *BackupManager) StreamBackup(dbName, filename string, w io.Writer) error {
	if !backupFilenameRe.MatchString(filename) {
		return &httpError{http.StatusBadRequest, "invalid backup filename"}
	}
	ok, err := b.st.Exists(filename)
	if err != nil {
		return err
	}
	if !ok {
		return &httpError{http.StatusNotFound, "backup not found: " + filename}
	}
	return b.st.WriteTo(filename, w)
}

// RestoreBackup replaces the database file with the given backup.
func (b *BackupManager) RestoreBackup(dbName, filename string) error {
	if !backupFilenameRe.MatchString(filename) {
		return &httpError{http.StatusBadRequest, "invalid backup filename"}
	}
	if dbNameFromFilename(filename) != dbName {
		return &httpError{http.StatusBadRequest, "backup does not belong to database " + dbName}
	}

	ok, err := b.st.Exists(filename)
	if err != nil {
		return err
	}
	if !ok {
		return &httpError{http.StatusNotFound, "backup not found: " + filename}
	}

	dbPath, err := b.dbm.getPath(dbName)
	if err != nil {
		return err
	}

	// Close the connection so we can safely overwrite the file.
	b.dbm.closeDB(dbName)

	if err := b.st.Get(filename, dbPath); err != nil {
		return fmt.Errorf("restore copy: %w", err)
	}

	// Remove stale WAL/SHM sidecars so the next open sees clean state.
	os.Remove(dbPath + "-wal")
	os.Remove(dbPath + "-shm")
	return nil
}

// DeleteBackup removes a backup file.
func (b *BackupManager) DeleteBackup(dbName, filename string) error {
	if !backupFilenameRe.MatchString(filename) {
		return &httpError{http.StatusBadRequest, "invalid backup filename"}
	}
	ok, err := b.st.Exists(filename)
	if err != nil {
		return err
	}
	if !ok {
		return &httpError{http.StatusNotFound, "backup not found: " + filename}
	}
	return b.st.Delete(filename)
}

// BackupAll creates backups of every registered database plus registry.json.
func (b *BackupManager) BackupAll() ([]map[string]any, error) {
	var results []map[string]any
	for _, info := range b.dbm.list() {
		meta, err := b.CreateBackup(info.Name)
		if err != nil {
			slog.Warn("backup-all: failed", "db", info.Name, "err", err)
			continue
		}
		results = append(results, map[string]any{
			"database":   info.Name,
			"filename":   meta.Filename,
			"size_bytes": meta.SizeBytes,
			"created_at": meta.CreatedAt,
		})
	}

	// Also back up registry.json via the storage backend.
	if size, err := b.StoreRegistrySnapshot(); err != nil {
		slog.Warn("backup-all: registry snapshot failed", "err", err)
	} else {
		results = append(results, map[string]any{
			"database":   "registry",
			"filename":   registrySnapshotFilename,
			"size_bytes": size,
			"created_at": time.Now().UTC().Format(backupTimeFormat),
		})
	}

	// Configuration lives only in environment variables, which a wiped machine
	// takes with it. Store a redacted copy so the bucket describes how this
	// server was set up.
	if size, err := b.StoreConfigSnapshot(); err != nil {
		slog.Warn("backup-all: config snapshot failed", "err", err)
	} else {
		results = append(results, map[string]any{
			"database":   "config",
			"filename":   configSnapshotFilename,
			"size_bytes": size,
			"created_at": time.Now().UTC().Format(backupTimeFormat),
		})
	}

	if results == nil {
		results = []map[string]any{}
	}
	return results, nil
}

// configSnapshotFilename is a fixed key, so each run replaces the previous
// snapshot rather than accumulating. It deliberately does not match
// backupFilenameRe, which keeps it out of List() and out of rotation.
const configSnapshotFilename = "easydb-config.json"

// registrySnapshotFilename is the fixed key for registry.json. A fixed key
// rather than a timestamped one means the snapshot never accumulates, and the
// name cannot collide with the backups of a user database called "registry".
const registrySnapshotFilename = "easydb-registry.json"

// configSnapshotSchema versions the snapshot layout so a future reader can
// tell whether it understands the file.
const configSnapshotSchema = 1

// configSnapshot is a redacted, serialisable view of the server configuration.
//
// Secrets are excluded: API key values are never written (only how many exist)
// and AWS credentials are not held by the server at all — they come from the
// SDK's default credential chain.
type configSnapshot struct {
	Schema         int         `json:"schema"`
	WrittenAt      string      `json:"written_at"`
	Host           string      `json:"host"`
	Port           string      `json:"port"`
	DataDir        string      `json:"data_dir"`
	AdminEnabled   bool        `json:"admin_enabled"`
	CORSOrigins    []string    `json:"cors_origins"`
	BackupMaxCount int         `json:"backup_max_count"`
	BackupSchedule string      `json:"backup_schedule"`
	BackupDir      string      `json:"backup_dir"`
	InitialDB      string      `json:"initial_db"`
	BackupStorage  string      `json:"backup_storage"`
	S3Bucket       string      `json:"s3_bucket"`
	S3Prefix       string      `json:"s3_prefix"`
	S3Region       string      `json:"s3_region"`
	S3Endpoint     string      `json:"s3_endpoint"`
	Auth           authSummary `json:"auth"`
}

// authSummary records that authentication was enabled without recording the
// secrets themselves.
type authSummary struct {
	APIKeysConfigured bool `json:"api_keys_configured"`
	APIKeyCount       int  `json:"api_key_count"`
}

// newConfigSnapshot copies the operator-visible configuration into a
// serialisable form written at now.
func newConfigSnapshot(cfg *Config, now time.Time) configSnapshot {
	storage := "local"
	if cfg.BackupS3Bucket != "" {
		storage = "s3"
	}
	return configSnapshot{
		Schema:         configSnapshotSchema,
		WrittenAt:      now.Format(time.RFC3339),
		Host:           cfg.Host,
		Port:           cfg.Port,
		DataDir:        cfg.DataDir,
		AdminEnabled:   cfg.AdminEnabled,
		CORSOrigins:    append([]string(nil), cfg.CORSOrigins...),
		BackupMaxCount: cfg.BackupMax,
		BackupSchedule: cfg.BackupSchedule,
		BackupDir:      cfg.BackupDir,
		InitialDB:      cfg.InitialDB,
		BackupStorage:  storage,
		S3Bucket:       cfg.BackupS3Bucket,
		S3Prefix:       cfg.BackupS3Prefix,
		S3Region:       cfg.BackupS3Region,
		S3Endpoint:     cfg.BackupS3Endpoint,
		Auth: authSummary{
			APIKeysConfigured: len(cfg.APIKeys) > 0,
			APIKeyCount:       len(cfg.APIKeys),
		},
	}
}

// StoreRegistrySnapshot copies registry.json to the backup backend under a
// fixed key, replacing any previous copy. Returns the bytes stored.
func (b *BackupManager) StoreRegistrySnapshot() (int64, error) {
	src := b.dbm.registryPath()
	if _, err := os.Stat(src); err != nil {
		return 0, fmt.Errorf("read registry: %w", err)
	}
	size, err := b.st.Put(registrySnapshotFilename, src)
	if err != nil {
		return 0, fmt.Errorf("store registry snapshot: %w", err)
	}
	return size, nil
}

// StoreConfigSnapshot writes a redacted copy of the configuration to the backup
// backend, replacing any previous copy. Returns the bytes stored.
func (b *BackupManager) StoreConfigSnapshot() (int64, error) {
	data, err := json.MarshalIndent(newConfigSnapshot(b.cfg, time.Now().UTC()), "", "  ")
	if err != nil {
		return 0, fmt.Errorf("marshal config snapshot: %w", err)
	}

	// Put takes a source path, so round-trip through a temp file.
	tmp, err := os.CreateTemp("", "easydb-config-*.json")
	if err != nil {
		return 0, fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return 0, fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("close temp file: %w", err)
	}

	size, err := b.st.Put(configSnapshotFilename, tmpPath)
	if err != nil {
		return 0, fmt.Errorf("store config snapshot: %w", err)
	}
	return size, nil
}

// rotateBackups deletes oldest backups when count exceeds BackupMax.
func (b *BackupManager) rotateBackups(dbName string) {
	metas, err := b.st.List(dbName + "_")
	if err != nil || len(metas) <= b.cfg.BackupMax {
		return
	}
	// List is newest-first; oldest are at the end.
	for _, m := range metas[b.cfg.BackupMax:] {
		if err := b.st.Delete(m.Filename); err != nil {
			slog.Warn("rotate: delete failed", "file", m.Filename, "err", err)
		}
	}
}

// startScheduler runs periodic backups if BACKUP_SCHEDULE is configured.
func (b *BackupManager) startScheduler(ctx context.Context) {
	interval, err := parseSchedule(b.cfg.BackupSchedule)
	if err != nil || interval <= 0 {
		return
	}
	slog.Info("backup scheduler started", "interval", interval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			slog.Info("scheduled backup starting")
			if _, err := b.BackupAll(); err != nil {
				slog.Error("scheduled backup failed", "err", err)
			} else {
				slog.Info("scheduled backup complete")
			}
		case <-ctx.Done():
			return
		}
	}
}

// parseSchedule parses strings like "30s", "5m", "6h", "1d".
func parseSchedule(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	s = strings.TrimSpace(strings.ToLower(s))
	if len(s) < 2 {
		return 0, fmt.Errorf("invalid schedule: %q", s)
	}
	unit := s[len(s)-1]
	n, err := strconv.ParseFloat(s[:len(s)-1], 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid schedule: %q", s)
	}
	switch unit {
	case 's':
		return time.Duration(n * float64(time.Second)), nil
	case 'm':
		return time.Duration(n * float64(time.Minute)), nil
	case 'h':
		return time.Duration(n * float64(time.Hour)), nil
	case 'd':
		return time.Duration(n * float64(24*time.Hour)), nil
	default:
		return 0, fmt.Errorf("invalid schedule unit %q in %q", string(unit), s)
	}
}

// dbNameFromPath extracts a valid database name from a file path.
func dbNameFromPath(path string) string {
	base := filepath.Base(path)
	ext := filepath.Ext(base)
	name := strings.TrimSuffix(base, ext)
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	result := b.String()
	if len(result) > 64 {
		result = result[:64]
	}
	if result == "" {
		result = "db"
	}
	return result
}
