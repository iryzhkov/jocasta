package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/iryzhkov/jocasta/internal/markdown"
	"github.com/iryzhkov/jocasta/pkg/api"
	"golang.org/x/text/unicode/norm"
	_ "modernc.org/sqlite"
)

type Config struct {
	Path                                            string
	MaxDocumentBytes, MaxStorageBytes, MinFreeBytes int64
	// Maintenance marks a command that may run beside a live server, such as
	// `jocastad backup`. It never creates, upgrades or compacts the database
	// and refuses any schema but the current one: only the server upgrades,
	// so an older server is never left running on a newer schema.
	Maintenance bool
}

// schemaVersion is the user_version this binary reads and writes.
const schemaVersion = 3

// lockSchema serializes schema creation, upgrade and compaction across
// processes. Waiting openers re-read user_version once they hold it.
//
// The lock is a sidecar of the resolved database path, so a symlinked name
// shares it. It is world-readable and flock works on a read-only descriptor,
// so a sidecar created by root (an operator's maintenance command) does not
// lock out the service user. It holds no data.
func lockSchema(path string) (*os.File, error) {
	name := path + ".lock"
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0644)
	if err == nil {
		// The umask may have narrowed the mode; only the owner can widen it.
		if err = f.Chmod(0644); err != nil {
			if info, serr := f.Stat(); serr != nil || info.Mode().Perm()&0044 != 0044 {
				f.Close()
				return nil, fmt.Errorf("schema lock %s is not world-readable (chmod 0644 it): %w", name, err)
			}
		}
	} else {
		if f, err = os.Open(name); err != nil {
			return nil, fmt.Errorf("schema lock %s: %w", name, err)
		}
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("schema lock %s: %w", name, err)
	}
	return f, nil
}

type Store struct {
	db        *sql.DB
	cfg       Config
	mu        sync.Mutex
	cursorKey [32]byte
}

func Invalid(message string) error { return &api.Error{Code: "invalid_input", Message: message} }
func Open(cfg Config) (*Store, error) {
	if cfg.MaxDocumentBytes == 0 {
		cfg.MaxDocumentBytes = 16 << 20
	}
	if cfg.MaxStorageBytes == 0 {
		cfg.MaxStorageBytes = 10 << 30
	}
	if cfg.MinFreeBytes == 0 {
		cfg.MinFreeBytes = 1 << 30
	}
	// Resolve a symlinked name once, so the lock, migration backup, WAL and
	// disk checks all refer to the file SQLite actually opens.
	if resolved, err := filepath.EvalSymlinks(cfg.Path); err == nil {
		cfg.Path = resolved
	} else if info, lerr := os.Lstat(cfg.Path); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		// Creating through a dangling link would lock the alias, not the target.
		return nil, fmt.Errorf("database path %s is a dangling symlink", cfg.Path)
	}
	// The driver treats everything after '?' as connection parameters.
	if strings.ContainsRune(cfg.Path, '?') {
		return nil, fmt.Errorf("database path %s must not contain '?'", cfg.Path)
	}
	if cfg.Maintenance {
		if _, err := os.Stat(cfg.Path); err != nil {
			return nil, fmt.Errorf("maintenance requires an existing database: %w", err)
		}
	} else if err := os.MkdirAll(filepath.Dir(cfg.Path), 0700); err != nil {
		return nil, err
	}
	lock, err := lockSchema(cfg.Path)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	file, err := os.OpenFile(cfg.Path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	file.Close()
	db, err := sql.Open("sqlite", cfg.Path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, cfg: cfg}
	if _, err = rand.Read(s.cursorKey[:]); err != nil {
		db.Close()
		return nil, err
	}
	fail := func(err error) (*Store, error) { db.Close(); return nil, err }
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fail(err)
	}
	if version > schemaVersion {
		return fail(fmt.Errorf("unsupported database schema %d; binary supports %d", version, schemaVersion))
	}
	if cfg.Maintenance && version != schemaVersion {
		return fail(fmt.Errorf("database schema %d; maintenance needs schema %d: stop older servers, then start this version's server to upgrade", version, schemaVersion))
	}
	// journal_size_limit truncates the WAL after checkpoints, so a large
	// transaction such as VACUUM does not leave a large WAL file behind.
	if _, err = db.Exec("PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA foreign_keys=ON; PRAGMA journal_size_limit=67108864;"); err != nil {
		return fail(err)
	}
	if version == 0 {
		_, err = db.Exec(`BEGIN IMMEDIATE;
 CREATE TABLE IF NOT EXISTS documents(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, path TEXT NOT NULL UNIQUE, title TEXT NOT NULL, kind TEXT NOT NULL, archived INTEGER NOT NULL, updated_at TEXT NOT NULL, snapshot TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS revisions(id TEXT NOT NULL, revision INTEGER NOT NULL, snapshot TEXT NOT NULL, encoding INTEGER, body BLOB, PRIMARY KEY(id,revision));
 CREATE TABLE IF NOT EXISTS paths(path TEXT PRIMARY KEY,id TEXT NOT NULL REFERENCES documents(id));
 CREATE TABLE IF NOT EXISTS receipts(actor TEXT NOT NULL,key TEXT NOT NULL,digest TEXT NOT NULL,response TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(actor,key));
 CREATE TABLE IF NOT EXISTS activity(id TEXT PRIMARY KEY, last_active TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS state(singleton INTEGER PRIMARY KEY CHECK(singleton=1),generation INTEGER NOT NULL);
 INSERT OR IGNORE INTO state VALUES(1,0);
 ` + createSearch + `
 CREATE TABLE search_rows(rowid INTEGER PRIMARY KEY,id TEXT NOT NULL UNIQUE);
 PRAGMA user_version=3; COMMIT;`)
		if err != nil {
			return fail(err)
		}
	}
	// Back up the authoritative database through SQLite before changing its schema.
	backupBefore := func(schema int) (string, error) {
		backup := fmt.Sprintf("%s.pre-v%d.%s.db", cfg.Path, schema, time.Now().UTC().Format("20060102T150405.000000000"))
		usage, e := s.DiskUsage()
		if e != nil {
			return "", e
		}
		if usage.FreeBytes-usage.DatabaseBytes-usage.WALBytes < cfg.MinFreeBytes {
			return "", &api.Error{Code: "storage_full", Message: "insufficient migration backup headroom"}
		}
		started := time.Now()
		if e = s.Backup(context.Background(), backup); e != nil {
			return "", fmt.Errorf("pre-migration backup: %w", e)
		}
		log.Printf("schema %d migration: pre-migration backup %s written in %s", schema, backup, time.Since(started).Round(time.Second))
		return backup, nil
	}
	if version == 1 {
		backup, e := backupBefore(2)
		if e != nil {
			return fail(e)
		}
		if _, e = db.Exec("BEGIN IMMEDIATE; CREATE TABLE search_rows(rowid INTEGER PRIMARY KEY,id TEXT NOT NULL UNIQUE); INSERT INTO search_rows SELECT rowid,id FROM search; PRAGMA user_version=2; COMMIT;"); e != nil {
			return fail(fmt.Errorf("schema 2 migration failed; backup %s: %w", backup, e))
		}
		version = 2
	}
	if version == 2 {
		// Schema 3 stores revision content compressed and delta-encoded (see
		// revisions.go); existing rows keep their full JSON until compacted
		// below. It also rebuilds the full-text index without its own copy of
		// every document's text.
		backup, e := backupBefore(3)
		if e != nil {
			return fail(e)
		}
		if _, e = db.Exec("BEGIN IMMEDIATE; ALTER TABLE revisions ADD COLUMN encoding INTEGER; ALTER TABLE revisions ADD COLUMN body BLOB; DROP TABLE search; " + createSearch + " DELETE FROM search_rows; " + fillSearch + " UPDATE state SET generation=generation+1 WHERE singleton=1; PRAGMA user_version=3; COMMIT;"); e != nil {
			return fail(fmt.Errorf("schema 3 migration failed; backup %s: %w", backup, e))
		}
	}
	if _, err = db.Exec("CREATE TABLE IF NOT EXISTS activity(id TEXT PRIMARY KEY,last_active TEXT NOT NULL); INSERT OR IGNORE INTO activity SELECT id,strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM documents;"); err != nil {
		return fail(err)
	}
	if cfg.Maintenance {
		return s, nil
	}
	started := time.Now()
	converted, err := s.compactRevisions(context.Background())
	if err != nil {
		return fail(fmt.Errorf("revision compaction: %w", err))
	}
	if converted > 0 {
		log.Printf("revision compaction: %d revisions converted in %s", converted, time.Since(started).Round(time.Second))
	}
	// Reclamation only returns space. A failure (no workspace for VACUUM, a
	// busy reader) must not keep the server down; the free-page threshold
	// persists in the file, so the next start retries.
	if err = s.reclaim(); err != nil {
		log.Printf("space reclamation deferred: %v", err)
	}
	return s, nil
}

// reclaim vacuums when at least a quarter of the file (and 4 MiB) is free
// pages. It keys on the file's state rather than on this run's work, so a
// restart after compaction but before VACUUM still reclaims the space.
func (s *Store) reclaim() error {
	var pages, free, size int64
	for pragma, v := range map[string]*int64{"page_count": &pages, "freelist_count": &free, "page_size": &size} {
		if err := s.db.QueryRow("PRAGMA " + pragma).Scan(v); err != nil {
			return err
		}
	}
	vacuumed := false
	if free*4 >= pages && free*size >= 4<<20 {
		usage, err := s.DiskUsage()
		if err != nil {
			return err
		}
		// VACUUM writes the new database through the WAL: room for one more copy.
		if usage.FreeBytes-(pages-free)*size < s.cfg.MinFreeBytes {
			return fmt.Errorf("%d free pages; not enough disk headroom to vacuum", free)
		}
		started := time.Now()
		if _, err = s.db.Exec("VACUUM"); err != nil {
			return fmt.Errorf("vacuum of %d free pages: %w", free, err)
		}
		log.Printf("vacuum reclaimed %d of %d pages in %s", free, pages, time.Since(started).Round(time.Second))
		vacuumed = true
	}
	// Truncate the WAL that VACUUM wrote through, or a large one left by an
	// earlier start whose truncation a reader deferred; otherwise a WAL is
	// left to normal checkpoints.
	if st, err := os.Stat(s.cfg.Path + "-wal"); !vacuumed && (err != nil || st.Size() <= 64<<20) {
		return nil
	}
	var busy, logged, checkpointed int64
	if err := s.db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logged, &checkpointed); err != nil {
		return err
	}
	if busy != 0 {
		// A reader held the WAL. Writes reset it later and journal_size_limit
		// then truncates it; an idle service retries at its next start.
		log.Printf("WAL truncation deferred: %d of %d frames checkpointed while a reader was active", checkpointed, logged)
	}
	return nil
}
func (s *Store) Close() error { return s.db.Close() }
func NormalizePath(path string) (string, error) {
	path = norm.NFC.String(path)
	if !utf8.ValidString(path) || len(path) > 1024 || !strings.Contains(path, "/") {
		return "", Invalid("path must be valid UTF-8, at most 1024 bytes and include a project namespace")
	}
	for _, r := range path {
		if unicode.IsControl(r) || r == '\\' {
			return "", Invalid("path cannot contain controls or backslashes")
		}
	}
	for i, p := range strings.Split(path, "/") {
		if p == "" || p == "." || p == ".." || (i == 0 && strings.HasPrefix(p, "_")) {
			return "", Invalid("path contains an empty, traversal or reserved segment")
		}
	}
	return path, nil
}
func Hash(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}
func Title(d api.Document) string {
	if d.Title != "" {
		return d.Title
	}
	c := d.Content
	if len(c) > 65536 {
		c = c[:65536]
	}
	for _, line := range strings.Split(c, "\n") {
		if strings.HasPrefix(line, "#") {
			line = strings.TrimSpace(strings.TrimLeft(line, "#"))
			if line != "" {
				r := []rune(line)
				if len(r) > 256 {
					r = r[:256]
				}
				return string(r)
			}
		}
	}
	p := strings.Split(d.Path, "/")
	r := []rune(p[len(p)-1])
	if len(r) > 256 {
		r = r[:256]
	}
	return string(r)
}

// The full-text index is contentless (schema 3): it holds only the inverted
// index and never returns column values, because documents already keeps the
// text. Rows are therefore keyed by the documents rowid on rebuild, and
// search_rows maps them back to document IDs.
const (
	createSearch = "CREATE VIRTUAL TABLE IF NOT EXISTS search USING fts5(id UNINDEXED,path,title,content,tokenize='unicode61',content='',contentless_delete=1);"
	fillSearch   = "INSERT INTO search(rowid,id,path,title,content) SELECT rowid,id,path,title,json_extract(snapshot,'$.content') FROM documents; INSERT INTO search_rows(rowid,id) SELECT rowid,id FROM documents;"
)

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func resolve(ctx context.Context, q querier, path, id string, revision int64) (api.Document, bool, error) {
	var d api.Document
	if (path == "") == (id == "") {
		return d, false, Invalid("supply exactly one path or id")
	}
	if path != "" {
		var err error
		path, err = NormalizePath(path)
		if err != nil {
			return d, false, err
		}
		if !allowedPath(ctx, path) {
			return d, false, notFound(sql.ErrNoRows)
		}
		err = q.QueryRowContext(ctx, "SELECT id FROM paths WHERE path=?", path).Scan(&id)
		if err != nil {
			return d, false, notFound(err)
		}
	}
	if access(ctx) != nil {
		var current string
		if err := q.QueryRowContext(ctx, "SELECT path FROM documents WHERE id=?", id).Scan(&current); err != nil {
			return d, false, notFound(err)
		}
		if !allowedPath(ctx, current) {
			return d, false, notFound(sql.ErrNoRows)
		}
	}
	if revision > 0 {
		var err error
		if d, err = loadRevision(ctx, q, id, revision); err != nil {
			return d, false, err
		}
	} else {
		var raw string
		if err := q.QueryRowContext(ctx, "SELECT snapshot FROM documents WHERE id=?", id).Scan(&raw); err != nil {
			return d, false, notFound(err)
		}
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			return d, false, err
		}
	}
	if !allowedPath(ctx, d.Path) {
		return api.Document{}, false, notFound(sql.ErrNoRows)
	}
	return d, path != "" && path != d.Path, nil
}
func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return &api.Error{Code: "not_found", Message: "document or revision does not exist"}
	}
	return err
}
func (s *Store) Get(ctx context.Context, path, id string, revision int64) (api.Receipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if revision < 0 {
		return api.Receipt{}, Invalid("revision must be positive")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return api.Receipt{}, err
	}
	defer tx.Rollback()
	d, alias, err := resolve(ctx, tx, path, id, revision)
	if err != nil {
		return api.Receipt{}, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO activity VALUES(?,?) ON CONFLICT(id) DO UPDATE SET last_active=excluded.last_active", d.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return api.Receipt{}, err
	}
	if err = tx.Commit(); err != nil {
		return api.Receipt{}, err
	}
	return receipt(d, path, id, alias), nil
}
func receipt(d api.Document, path, id string, alias bool) api.Receipt {
	ref := path
	if ref == "" {
		ref = id
	}
	lines := strings.Count(d.Content, "\n")
	if d.Content != "" && !strings.HasSuffix(d.Content, "\n") {
		lines++
	}
	return api.Receipt{Version: api.Version, Document: d, RequestedReference: ref, Alias: alias, FullDocumentHash: d.ContentHash, TotalLines: lines}
}
func (s *Store) checkBudget(extra int64) error {
	var size int64
	for _, p := range []string{s.cfg.Path, s.cfg.Path + "-wal", s.cfg.Path + "-shm"} {
		if st, err := os.Stat(p); err == nil {
			size += st.Size()
		}
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(filepath.Dir(s.cfg.Path), &fs); err != nil {
		return err
	}
	if size+extra > s.cfg.MaxStorageBytes || int64(fs.Bavail)*int64(fs.Bsize)-extra < s.cfg.MinFreeBytes {
		return &api.Error{Code: "storage_full", Message: "storage budget or reserved disk headroom reached"}
	}
	return nil
}
func (s *Store) Mutate(ctx context.Context, actor, key string, m api.Mutation) (api.Receipt, error) {
	return s.mutate(ctx, actor, key, m, nil)
}
func (s *Store) mutate(ctx context.Context, actor, key string, m api.Mutation, edit *EditRequest) (api.Receipt, error) {
	var empty api.Receipt
	if err := requireDocumentWrite(ctx, actor); err != nil {
		return empty, err
	}
	if actor == "" || key == "" || len(key) > 256 {
		return empty, Invalid("idempotency key is required and must be at most 256 bytes")
	}
	if len(m.Message) > 4096 {
		return empty, Invalid("message exceeds 4096 bytes")
	}
	if m.Content != nil && (int64(len(*m.Content)) > s.cfg.MaxDocumentBytes || !utf8.ValidString(*m.Content) || strings.ContainsRune(*m.Content, 0)) {
		return empty, Invalid("content must be valid UTF-8 without NUL and within document byte limit")
	}
	for _, p := range []*string{m.Title, m.Kind} {
		if p != nil && (len(*p) > 1024 || !utf8.ValidString(*p) || strings.ContainsRune(*p, 0)) {
			return empty, Invalid("title/kind must be valid UTF-8 without NUL and at most 1024 bytes")
		}
	}
	raw, _ := json.Marshal(m)
	digest := Hash(string(raw))
	if edit != nil {
		raw, _ = json.Marshal(edit)
		digest = Hash("jocasta.edit/v1\x00" + string(raw))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	// Acquire SQLite's write lock before reading the current revision.
	if _, err = tx.ExecContext(ctx, "UPDATE state SET generation=generation WHERE singleton=1"); err != nil {
		return empty, err
	}
	var priorDigest, prior string
	err = tx.QueryRowContext(ctx, "SELECT digest,response FROM receipts WHERE actor=? AND key=?", actor, key).Scan(&priorDigest, &prior)
	if err == nil {
		if priorDigest != digest {
			return empty, &api.Error{Code: "idempotency_conflict", Message: "key was already used with different input"}
		}
		var r api.Receipt
		err = json.Unmarshal([]byte(prior), &r)
		return r, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	var d api.Document
	var alias bool
	// superseded is the content of the revision this write replaces; the new
	// revision is stored as a delta against it.
	var superseded *string
	changed := true
	switch m.Operation {
	case "create":
		if m.ID != "" || m.IfRevision != 0 || m.Content == nil {
			return empty, Invalid("create requires path/content and no id or if_revision")
		}
		d.Path, err = NormalizePath(m.Path)
		if err != nil {
			return empty, err
		}
		var exists string
		err = tx.QueryRowContext(ctx, "SELECT id FROM paths WHERE path=?", d.Path).Scan(&exists)
		if err == nil {
			return empty, &api.Error{Code: "conflict", Message: "path or alias already reserved", ID: exists}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return empty, err
		}
		b := make([]byte, 16)
		if _, err = rand.Read(b); err != nil {
			return empty, err
		}
		d.ID = hex.EncodeToString(b)
		d.Content = *m.Content
	default:
		d, alias, err = resolve(ctx, tx, m.Path, m.ID, 0)
		if err != nil {
			return empty, err
		}
		if m.IfRevision <= 0 {
			return empty, Invalid("mutation requires a positive if_revision")
		}
		if d.Revision != m.IfRevision {
			// Mutate stamps the actor on every write, so the writer of the
			// current revision is in hand here and travels with the refusal.
			return empty, &api.Error{Code: "conflict", Message: "document changed; reread and reconcile", ExpectedRevision: m.IfRevision, CurrentRevision: d.Revision, ID: d.ID, Actor: d.Actor}
		}
		old := d
		superseded = &old.Content
		if edit != nil {
			start, end := 0, len(d.Content)
			if edit.Section != nil {
				idx, e := markdown.Scan(d.Content)
				if e != nil {
					return empty, Invalid(e.Error())
				}
				h, e := idx.Select(*edit.Section)
				if e != nil {
					return empty, sectionError(e)
				}
				start, end = h.Start, h.End
			}
			text := d.Content[start:end]
			first := strings.Index(text, edit.Old)
			if first < 0 || strings.Contains(text[first+1:], edit.Old) {
				return empty, &api.Error{Code: "edit_match", Message: "old must match exactly once in selected range"}
			}
			at := start + strings.Index(text, edit.Old)
			content := d.Content[:at] + edit.New + d.Content[at+len(edit.Old):]
			if int64(len(content)) > s.cfg.MaxDocumentBytes {
				return empty, Invalid("edited content exceeds document byte limit")
			}
			m.Content = &content
		}
		switch m.Operation {
		case "put":
			if m.Content != nil {
				d.Content = *m.Content
			}
		case "move":
			d.Path, err = NormalizePath(m.Destination)
			if err != nil {
				return empty, err
			}
		case "archive":
			d.Archived = true
		case "unarchive":
			d.Archived = false
		case "restore":
			if m.SourceRevision <= 0 {
				return empty, Invalid("restore requires positive source_revision")
			}
			source, _, e := resolve(ctx, tx, "", d.ID, m.SourceRevision)
			if e != nil {
				return empty, e
			}
			d.Content = source.Content
			d.Title = source.Title
			d.Kind = source.Kind
		default:
			return empty, Invalid("unknown mutation operation")
		}
		if m.Title != nil {
			d.Title = *m.Title
		}
		if m.Kind != nil {
			d.Kind = *m.Kind
		}
		changed = d.Content != old.Content || d.Title != old.Title || d.Kind != old.Kind || d.Path != old.Path || d.Archived != old.Archived
	}
	if m.Operation == "create" {
		if m.Title != nil {
			d.Title = *m.Title
		}
		if m.Kind != nil {
			d.Kind = *m.Kind
		}
	}
	if changed {
		encodedSnapshot, _ := json.Marshal(d)
		if err = s.checkBudget(int64(len(encodedSnapshot))*12 + 65536); err != nil {
			return empty, err
		}
		var owner string
		err = tx.QueryRowContext(ctx, "SELECT id FROM paths WHERE path=?", d.Path).Scan(&owner)
		if err == nil && owner != d.ID {
			return empty, &api.Error{Code: "conflict", Message: "destination path or alias already reserved", ID: owner}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return empty, err
		}
		d.Revision++
		d.Actor = actor
		d.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		d.ContentHash = Hash(d.Content)
		d.Message = m.Message
		snapshot, _ := json.Marshal(d)
		if _, err = tx.ExecContext(ctx, "INSERT INTO documents VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET revision=excluded.revision,path=excluded.path,title=excluded.title,kind=excluded.kind,archived=excluded.archived,updated_at=excluded.updated_at,snapshot=excluded.snapshot", d.ID, d.Revision, d.Path, Title(d), d.Kind, d.Archived, d.UpdatedAt, string(snapshot)); err != nil {
			return empty, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO paths VALUES(?,?)", d.Path, d.ID); err != nil {
			return empty, err
		}
		if err = insertRevision(ctx, tx, d, superseded); err != nil {
			return empty, err
		}
		// A new document cannot have a projection. FTS5's UNINDEXED id is not
		// indexed; deleting on create would scan the growing corpus on every import.
		if m.Operation != "create" {
			if _, err = tx.ExecContext(ctx, "DELETE FROM search WHERE rowid=(SELECT rowid FROM search_rows WHERE id=?)", d.ID); err != nil {
				return empty, err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM search_rows WHERE id=?", d.ID); err != nil {
				return empty, err
			}
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO search(id,path,title,content) VALUES(?,?,?,?)", d.ID, d.Path, Title(d), d.Content); err != nil {
			return empty, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO search_rows(rowid,id) VALUES(last_insert_rowid(),?)", d.ID); err != nil {
			return empty, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE state SET generation=generation+1 WHERE singleton=1"); err != nil {
			return empty, err
		}
	}
	result := receipt(d, m.Path, m.ID, alias)
	// The useful answer of a write is the new revision. The content the caller
	// just sent does not travel back over the wire, and is not stored a second
	// time in the receipts table; the hash, the line count and the revision are
	// what a caller needs to verify the write, and get returns the bytes.
	result.Document.Content = ""
	response, _ := json.Marshal(result)
	if err = s.checkBudget(int64(len(response))*2 + 16384); err != nil {
		return empty, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO receipts VALUES(?,?,?,?,?)", actor, key, digest, string(response), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return empty, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO activity VALUES(?,?) ON CONFLICT(id) DO UPDATE SET last_active=excluded.last_active", d.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return empty, err
	}
	if err = tx.Commit(); err != nil {
		return empty, err
	}
	return result, nil
}
func (s *Store) Backup(ctx context.Context, destination string) error {
	if err := requireWrite(ctx); err != nil {
		return err
	}
	if _, err := os.Stat(destination); err == nil {
		return fmt.Errorf("backup destination exists")
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "VACUUM INTO ?", destination)
	if err == nil {
		err = os.Chmod(destination, 0600)
	}
	return err
}
func (s *Store) Reindex(ctx context.Context) error {
	if err := requireWrite(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM search_rows"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM search"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, fillSearch); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE state SET generation=generation+1 WHERE singleton=1")
	if err != nil {
		return err
	}
	return tx.Commit()
}

type DiskUsage struct{ DatabaseBytes, WALBytes, FreeBytes int64 }

func (s *Store) DiskUsage() (DiskUsage, error) {
	var d DiskUsage
	if st, err := os.Stat(s.cfg.Path); err == nil {
		d.DatabaseBytes = st.Size()
	}
	if st, err := os.Stat(s.cfg.Path + "-wal"); err == nil {
		d.WALBytes = st.Size()
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(filepath.Dir(s.cfg.Path), &fs); err != nil {
		return d, err
	}
	d.FreeBytes = int64(fs.Bavail) * int64(fs.Bsize)
	return d, nil
}
func (s *Store) Health(ctx context.Context) error {
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT generation FROM state").Scan(&n); err != nil {
		return err
	}
	return s.checkBudget(0)
}

// EditRequest is MCP-only. The original request, including exact selector and
// CAS, is domain-separated from legacy Mutation digests in the same receipt table.
type EditRequest struct {
	Path       string             `json:"path,omitempty"`
	ID         string             `json:"id,omitempty"`
	IfRevision int64              `json:"if_revision"`
	Old        string             `json:"old"`
	New        string             `json:"new"`
	Section    *markdown.Selector `json:"section,omitempty"`
	Message    string             `json:"message,omitempty"`
}

func (s *Store) Edit(ctx context.Context, actor, key string, e EditRequest) (api.Receipt, error) {
	if err := requireDocumentWrite(ctx, actor); err != nil {
		return api.Receipt{}, err
	}
	if (e.Path == "") == (e.ID == "") || e.IfRevision <= 0 || e.Old == "" {
		return api.Receipt{}, Invalid("edit requires exactly one path or id, positive if_revision and nonempty old")
	}
	for _, text := range []string{e.Old, e.New} {
		if !utf8.ValidString(text) || strings.ContainsRune(text, 0) || int64(len(text)) > s.cfg.MaxDocumentBytes {
			return api.Receipt{}, Invalid("edit text exceeds document bounds")
		}
	}
	return s.mutate(ctx, actor, key, api.Mutation{Operation: "put", Path: e.Path, ID: e.ID, IfRevision: e.IfRevision, Message: e.Message}, &e)
}
func sectionError(err error) error {
	var se *markdown.SelectionError
	if errors.As(err, &se) {
		lines := []int{}
		for _, h := range se.Candidates {
			lines = append(lines, h.Line)
		}
		b, _ := json.Marshal(lines)
		return &api.Error{Code: se.Code, Message: se.Error() + "; candidate heading_line values: " + string(b)}
	}
	return Invalid(err.Error())
}
