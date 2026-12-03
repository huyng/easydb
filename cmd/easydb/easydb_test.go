package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestServer creates a Server backed by a temp directory with a fresh DBManager.
func newTestServer(t *testing.T) (*Server, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "easydb-test-*")
	if err != nil {
		t.Fatal(err)
	}
	dbm, err := newDBManager(dir, false)
	if err != nil {
		os.RemoveAll(dir)
		t.Fatal(err)
	}
	cfg := &Config{} // no API keys — auth passthrough
	srv := newServer(cfg, dbm, nil)
	return srv, func() { os.RemoveAll(dir) }
}

// mustRegisterDB registers a new database and creates a table with a primary key.
func mustRegisterDB(t *testing.T, srv *Server, dbName string) {
	t.Helper()
	// Register DB via API
	rec := httptest.NewRecorder()
	body := fmt.Sprintf(`{"name":%q}`, dbName)
	req := httptest.NewRequest(http.MethodPost, "/api/databases", bytes.NewBufferString(body))
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register db: got %d, body: %s", rec.Code, rec.Body)
	}

	// Create table via raw query endpoint
	createSQL := `CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`
	rec2 := httptest.NewRecorder()
	qbody := fmt.Sprintf(`{"sql":%q}`, createSQL)
	req2 := httptest.NewRequest(http.MethodPost, "/api/databases/"+dbName+"/query", bytes.NewBufferString(qbody))
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("create table: got %d, body: %s", rec2.Code, rec2.Body)
	}
}

func TestGetRowByPK(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	// Insert a row
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/databases/testdb/tables/items/rows",
		bytes.NewBufferString(`{"id":1,"name":"alice"}`))
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("insert row: got %d, body: %s", rec.Code, rec.Body)
	}

	// GET by pk
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/api/databases/testdb/tables/items/rows/1", nil)
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("get row: got %d, body: %s", rec2.Code, rec2.Body)
	}

	var row map[string]any
	if err := json.NewDecoder(rec2.Body).Decode(&row); err != nil {
		t.Fatal(err)
	}
	if row["name"] != "alice" {
		t.Errorf("expected name=alice, got %v", row["name"])
	}
}

func TestGetRowByPK_NotFound(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/databases/testdb/tables/items/rows/999", nil)
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestUpdateRowByPK(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	// Insert
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/databases/testdb/tables/items/rows",
		bytes.NewBufferString(`{"id":2,"name":"bob"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("insert: got %d", rec.Code)
	}

	// Update via pk
	rec2 := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/databases/testdb/tables/items/rows/2",
		bytes.NewBufferString(`{"name":"bobby"}`))
	srv.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("update: got %d, body: %s", rec2.Code, rec2.Body)
	}

	// Verify
	rec3 := httptest.NewRecorder()
	srv.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/api/databases/testdb/tables/items/rows/2", nil))
	var row map[string]any
	json.NewDecoder(rec3.Body).Decode(&row)
	if row["name"] != "bobby" {
		t.Errorf("expected name=bobby, got %v", row["name"])
	}
}

func TestDeleteRowByPK(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	// Insert
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/databases/testdb/tables/items/rows",
		bytes.NewBufferString(`{"id":3,"name":"carol"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("insert: got %d", rec.Code)
	}

	// Delete via pk
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodDelete, "/api/databases/testdb/tables/items/rows/3", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("delete: got %d, body: %s", rec2.Code, rec2.Body)
	}

	// Confirm gone
	rec3 := httptest.NewRecorder()
	srv.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/api/databases/testdb/tables/items/rows/3", nil))
	if rec3.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", rec3.Code)
	}
}

func TestGetRowByRowid(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	// Insert a row and capture its rowid from the response
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/databases/testdb/tables/items/rows",
		bytes.NewBufferString(`{"id":10,"name":"dave"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("insert: got %d", rec.Code)
	}
	var inserted map[string]any
	json.NewDecoder(rec.Body).Decode(&inserted)
	rowid := fmt.Sprintf("%v", int64(inserted["lastrowid"].(float64)))

	// GET by rowid
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet,
		"/api/databases/testdb/tables/items/rows/rowid/"+rowid, nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("get by rowid: got %d, body: %s", rec2.Code, rec2.Body)
	}
	var row map[string]any
	json.NewDecoder(rec2.Body).Decode(&row)
	if row["name"] != "dave" {
		t.Errorf("expected name=dave, got %v", row["name"])
	}
}

func TestGetRowByRowid_NotFound(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/databases/testdb/tables/items/rows/rowid/9999", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

// TestPKRouteDoesNotConflictWithRowid verifies the {pk} wildcard doesn't match
// the literal "rowid" segment (which has its own dedicated routes).
func TestPKRouteDoesNotConflictWithRowid(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	// PUT .../rows/rowid/{rowid} must route to updateRowByRowid, not updateRow.
	// A table with no explicit PK would cause updateRow to return 400;
	// updateRowByRowid would return 400 only for missing body — use that to distinguish.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/databases/testdb/tables/items/rows/rowid/1",
		bytes.NewBufferString(`{"name":"test"}`))
	srv.ServeHTTP(rec, req)
	// Should reach updateRowByRowid (which works with rowid) — not a 404 routing error.
	if rec.Code == http.StatusNotFound {
		t.Fatalf("rowid route not found — {pk} wildcard may have swallowed it")
	}
}

func TestTransaction(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	body := `{"statements":[
		{"sql":"INSERT INTO items (id, name) VALUES (?,?)", "params":[100,"tx-alice"]},
		{"sql":"INSERT INTO items (id, name) VALUES (?,?)", "params":[101,"tx-bob"]}
	]}`
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/databases/testdb/transaction",
		bytes.NewBufferString(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("transaction: got %d, body: %s", rec.Code, rec.Body)
	}

	var resp map[string]any
	json.NewDecoder(rec.Body).Decode(&resp)
	results := resp["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	for i, r := range results {
		if r.(map[string]any)["rowcount"].(float64) != 1 {
			t.Errorf("result %d: expected rowcount=1", i)
		}
	}

	// Verify both rows exist
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/databases/testdb/tables/items/rows/100", nil))
	if rec2.Code != http.StatusOK {
		t.Errorf("row 100 not found after transaction")
	}
}

func TestTransactionRollback(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	// Second statement references a non-existent table — should roll back the first insert.
	body := `{"statements":[
		{"sql":"INSERT INTO items (id, name) VALUES (?,?)", "params":[200,"should-rollback"]},
		{"sql":"INSERT INTO nonexistent (x) VALUES (?)", "params":[1]}
	]}`
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/databases/testdb/transaction",
		bytes.NewBufferString(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on failure, got %d", rec.Code)
	}

	// Row 200 must not exist — transaction was rolled back.
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/databases/testdb/tables/items/rows/200", nil))
	if rec2.Code != http.StatusNotFound {
		t.Errorf("row 200 exists after rollback — transaction was not atomic")
	}
}

// TestBackupAllWritesConfigSnapshot verifies backup-all stores a redacted
// config manifest alongside the database backups.
func TestBackupAllWritesConfigSnapshot(t *testing.T) {
	dir := t.TempDir()
	dbm, err := newDBManager(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbm.register("mydb", ""); err != nil {
		t.Fatal(err)
	}

	db, err := dbm.openDB("mydb")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		Host:           "127.0.0.1",
		Port:           "8000",
		DataDir:        dir,
		BackupDir:      filepath.Join(dir, "backups"),
		BackupMax:      5,
		BackupSchedule: "6h",
		CORSOrigins:    []string{"https://example.com"},
		APIKeys:        []string{"secret-a", "secret-b"},
	}
	bkm, err := newBackupManager(cfg, dbm)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := bkm.BackupAll(); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(cfg.BackupDir, configSnapshotFilename))
	if err != nil {
		t.Fatalf("read config snapshot: %v", err)
	}
	for _, secret := range cfg.APIKeys {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("config snapshot leaked API key %q", secret)
		}
	}

	var snap configSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("parse config snapshot: %v", err)
	}
	if snap.Schema != configSnapshotSchema {
		t.Errorf("schema = %d, want %d", snap.Schema, configSnapshotSchema)
	}
	if !snap.Auth.APIKeysConfigured || snap.Auth.APIKeyCount != 2 {
		t.Errorf("auth = %+v, want 2 keys configured", snap.Auth)
	}
	if snap.Port != "8000" || snap.BackupSchedule != "6h" || snap.BackupStorage != "local" {
		t.Errorf("unexpected snapshot: %+v", snap)
	}

	// The snapshot must not surface as a restore candidate.
	metas, err := bkm.st.List("")
	if err != nil {
		t.Fatal(err)
	}
	var sawDB bool
	for _, m := range metas {
		if m.Filename == configSnapshotFilename {
			t.Error("config snapshot listed as a backup")
		}
		if dbNameFromFilename(m.Filename) == "mydb" {
			sawDB = true
		}
	}
	if !sawDB {
		t.Error("expected a database backup in the listing")
	}

	// The registry snapshot uses a fixed key and must not look like a backup.
	regRaw, err := os.ReadFile(filepath.Join(cfg.BackupDir, registrySnapshotFilename))
	if err != nil {
		t.Fatalf("read registry snapshot: %v", err)
	}
	var reg map[string]string
	if err := json.Unmarshal(regRaw, &reg); err != nil {
		t.Fatalf("registry snapshot is not JSON: %v", err)
	}
	if reg["mydb"] == "" {
		t.Errorf("registry snapshot missing mydb: %v", reg)
	}
	for _, m := range metas {
		if dbNameFromFilename(m.Filename) == "registry" {
			t.Errorf("registry snapshot listed as backup: %s", m.Filename)
		}
	}
}

// TestBackupAllRegistryNamedDatabase verifies a user database called
// "registry" keeps its backups separate from the registry.json snapshot.
func TestBackupAllRegistryNamedDatabase(t *testing.T) {
	dir := t.TempDir()
	dbm, err := newDBManager(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbm.register("registry", ""); err != nil {
		t.Fatal(err)
	}
	db, err := dbm.openDB("registry")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		DataDir:   dir,
		BackupDir: filepath.Join(dir, "backups"),
		BackupMax: 5,
	}
	bkm, err := newBackupManager(cfg, dbm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bkm.BackupAll(); err != nil {
		t.Fatal(err)
	}

	metas, err := bkm.ListBackups("registry")
	if err != nil {
		t.Fatal(err)
	}
	if len(metas) != 1 {
		t.Fatalf("got %d backups for db named registry, want 1: %v", len(metas), metas)
	}

	// The listed backup must be the SQLite file, not the registry.json copy.
	raw, err := os.ReadFile(filepath.Join(cfg.BackupDir, metas[0].Filename))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte("SQLite format 3\x00")) {
		t.Errorf("backup %s is not a SQLite file: %.20q", metas[0].Filename, raw)
	}
}

// TestBackupAllSnapshotsDoNotAccumulate verifies repeated runs replace the
// registry and config snapshots instead of adding new timestamped copies.
func TestBackupAllSnapshotsDoNotAccumulate(t *testing.T) {
	dir := t.TempDir()
	dbm, err := newDBManager(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbm.register("mydb", ""); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		DataDir:   dir,
		BackupDir: filepath.Join(dir, "backups"),
		BackupMax: 5,
	}
	bkm, err := newBackupManager(cfg, dbm)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := bkm.BackupAll(); err != nil {
			t.Fatal(err)
		}
	}

	entries, err := os.ReadDir(cfg.BackupDir)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, e := range entries {
		counts[e.Name()]++
	}
	if counts[registrySnapshotFilename] != 1 || counts[configSnapshotFilename] != 1 {
		t.Errorf("snapshots accumulated: %v", counts)
	}
	for name := range counts {
		if strings.HasPrefix(name, "registry_") {
			t.Errorf("unexpected timestamped registry snapshot: %s", name)
		}
	}
}

func TestTransactionEmptyStatements(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()
	mustRegisterDB(t, srv, "testdb")

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/databases/testdb/transaction",
		bytes.NewBufferString(`{"statements":[]}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty statements, got %d", rec.Code)
	}
}
