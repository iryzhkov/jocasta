package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iryzhkov/jocasta/pkg/api"
)

// prose returns deterministic, poorly compressible text, so size checks
// measure delta encoding rather than repetition.
func prose(seed int64, n int) string {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, 0, n+16)
	for len(b) < n {
		for i := 1 + r.Intn(9); i > 0; i-- {
			b = append(b, byte('a'+r.Intn(26)))
		}
		if r.Intn(12) == 0 {
			b = append(b, '\n')
		} else {
			b = append(b, ' ')
		}
	}
	return string(b[:n])
}

// edit inserts a short line at a deterministic position, the shape of most
// working-document updates.
func edit(content string, n int) string {
	at := (n * 7919) % (len(content) + 1)
	return content[:at] + fmt.Sprintf("\nedit %d: %s\n", n, prose(int64(n), 80)) + content[at:]
}

// history writes revisions of one document and returns the content of each,
// indexed by revision.
func history(t *testing.T, s *Store, path string, size, revisions int) (string, []string) {
	t.Helper()
	ctx := context.Background()
	content := prose(int64(len(path)), size)
	first := create(t, s, path, content)
	want := []string{"", content}
	for r := int64(1); r < int64(revisions); r++ {
		content = edit(content, int(r))
		if _, e := s.Mutate(ctx, "host", fmt.Sprintf("%s-%d", path, r), api.Mutation{Operation: "put", ID: first.Document.ID, IfRevision: r, Content: &content}); e != nil {
			t.Fatal(e)
		}
		want = append(want, content)
	}
	return first.Document.ID, want
}

func requireRevisions(t *testing.T, s *Store, id string, want []string) {
	t.Helper()
	for r := 1; r < len(want); r++ {
		got, e := s.Get(context.Background(), "", id, int64(r))
		if e != nil {
			t.Fatalf("revision %d: %v", r, e)
		}
		if got.Document.Revision != int64(r) || got.Document.Content != want[r] || got.Document.ContentHash != Hash(want[r]) {
			t.Fatalf("revision %d content differs", r)
		}
	}
}

// legacyRevisions rewrites matching rows into the schema 2 form: full JSON in
// snapshot, no encoding and no body.
func legacyRevisions(t *testing.T, s *Store, where string) {
	t.Helper()
	ctx := context.Background()
	rows, e := s.db.Query("SELECT id,revision FROM revisions WHERE " + where)
	if e != nil {
		t.Fatal(e)
	}
	var keys []revisionKey
	for rows.Next() {
		var k revisionKey
		if e = rows.Scan(&k.id, &k.revision); e != nil {
			t.Fatal(e)
		}
		keys = append(keys, k)
	}
	rows.Close()
	for _, k := range keys {
		d, e := loadRevision(ctx, s.db, k.id, k.revision)
		if e != nil {
			t.Fatal(e)
		}
		raw, _ := json.Marshal(d)
		if _, e = s.db.Exec("UPDATE revisions SET snapshot=?,encoding=NULL,body=NULL WHERE id=? AND revision=?", string(raw), k.id, k.revision); e != nil {
			t.Fatal(e)
		}
	}
}

// downgradeToSchemaTwo recreates the exact schema 2 layout: full JSON
// revisions and a full-text index that stores its own copy of the text.
func downgradeToSchemaTwo(t *testing.T, s *Store) {
	t.Helper()
	legacyRevisions(t, s, "1=1")
	if _, e := s.db.Exec(`ALTER TABLE revisions DROP COLUMN encoding; ALTER TABLE revisions DROP COLUMN body;
 DROP TABLE search; CREATE VIRTUAL TABLE search USING fts5(id UNINDEXED,path,title,content,tokenize='unicode61');
 DELETE FROM search_rows; INSERT INTO search(id,path,title,content) SELECT id,path,title,json_extract(snapshot,'$.content') FROM documents;
 INSERT INTO search_rows SELECT rowid,id FROM search; PRAGMA user_version=2;`); e != nil {
		t.Fatal(e)
	}
}

func TestRevisionHistoryIsDeltaEncoded(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	id, want := history(t, s, "project/ledger.md", 256<<10, 70)
	// Metadata-only revisions and a restore share the same storage path.
	last := int64(len(want) - 1)
	if _, e := s.Mutate(ctx, "host", "move", api.Mutation{Operation: "move", ID: id, IfRevision: last, Destination: "project/renamed.md"}); e != nil {
		t.Fatal(e)
	}
	want = append(want, want[last])
	if _, e := s.Mutate(ctx, "host", "restore", api.Mutation{Operation: "restore", ID: id, IfRevision: last + 1, SourceRevision: 3}); e != nil {
		t.Fatal(e)
	}
	want = append(want, want[3])
	requireRevisions(t, s, id, want)

	rows, e := s.db.Query("SELECT revision,encoding,length(body),snapshot FROM revisions WHERE id=? ORDER BY revision", id)
	if e != nil {
		t.Fatal(e)
	}
	defer rows.Close()
	var stored, raw int
	for rows.Next() {
		var revision, encoding int64
		var size int
		var meta string
		if e = rows.Scan(&revision, &encoding, &size, &meta); e != nil {
			t.Fatal(e)
		}
		if strings.Contains(meta, want[revision][:64]) {
			t.Fatalf("revision %d metadata still carries content", revision)
		}
		keyframe := revision == 1 || revision == 33 || revision == 65
		if keyframe != (encoding == encodingKeyframe) {
			t.Fatalf("revision %d encoding %d", revision, encoding)
		}
		// The restore rewrites most of the document, so it is not a small delta.
		if !keyframe && revision != last+2 && size > 4096 {
			t.Fatalf("revision %d delta is %d bytes", revision, size)
		}
		stored += size
		raw += len(want[revision])
	}
	if stored*10 > raw/2 {
		t.Fatalf("history stores %d bytes for %d bytes of revisions", stored, raw)
	}
	p, e := s.History(ctx, "", id, 200, "")
	if e != nil || len(p.Documents) != len(want)-1 {
		t.Fatalf("history %d %v", len(p.Documents), e)
	}
	for _, d := range p.Documents {
		if d.Content != "" || d.ContentHash != Hash(want[d.Revision]) {
			t.Fatalf("history metadata for revision %d", d.Revision)
		}
	}
}

func TestEmptyContentRevisions(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	first := create(t, s, "project/empty", "")
	want := []string{"", ""}
	for r, content := range []string{"x", "", "y\n", "y\nz"} {
		c := content
		if _, e := s.Mutate(ctx, "host", fmt.Sprint(r), api.Mutation{Operation: "put", ID: first.Document.ID, IfRevision: int64(r + 1), Content: &c}); e != nil {
			t.Fatal(e)
		}
		want = append(want, content)
	}
	requireRevisions(t, s, first.Document.ID, want)
}

func TestRevisionReadRefusesDamagedHistory(t *testing.T) {
	s := testStore(t)
	id, _ := history(t, s, "project/damaged", 8192, 4)
	// A body that decodes cleanly but to the wrong bytes fails the hash check.
	_, forged, e := encodeRevisionBody("forged", nil)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.db.Exec("UPDATE revisions SET body=? WHERE id=? AND revision=1", forged, id); e != nil {
		t.Fatal(e)
	}
	for _, r := range []int64{1, 2, 4} {
		if _, e = s.Get(context.Background(), "", id, r); e == nil {
			t.Fatalf("revision %d read from damaged history", r)
		}
	}
	// A torn delta frame fails its checksum; the revisions before it still read.
	torn, want := history(t, s, "project/torn", 8192, 4)
	if _, e = s.db.Exec("UPDATE revisions SET body=substr(body,1,length(body)-3) WHERE id=? AND revision=3", torn); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Get(context.Background(), "", torn, 3); e == nil {
		t.Fatal("truncated delta decoded")
	}
	requireRevisions(t, s, torn, want[:3])
	if _, e = s.Get(context.Background(), "", id, 9); code(e) != "not_found" {
		t.Fatalf("missing revision: %v", e)
	}
}

func TestPartiallyCompactedHistoryReadsAndResumes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partial.db")
	s, e := Open(Config{Path: path, MinFreeBytes: 1})
	if e != nil {
		t.Fatal(e)
	}
	id, want := history(t, s, "project/partial", 32<<10, 40)
	// An interrupted compaction leaves schema 2 rows below converted deltas.
	legacyRevisions(t, s, "revision<=20")
	requireRevisions(t, s, id, want)
	s.Close()
	s, e = Open(Config{Path: path, MinFreeBytes: 1})
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var legacy int
	if e = s.db.QueryRow("SELECT count(*) FROM revisions WHERE body IS NULL").Scan(&legacy); e != nil || legacy != 0 {
		t.Fatalf("legacy rows left %d %v", legacy, e)
	}
	requireRevisions(t, s, id, want)
}

func TestSchemaTwoMigrationCompactsHistory(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v2.db")
	s, e := Open(Config{Path: path, MinFreeBytes: 1})
	if e != nil {
		t.Fatal(e)
	}
	id, want := history(t, s, "project/big.md", 128<<10, 45)
	smallID, small := history(t, s, "project/small.md", 300, 3)
	moveSmall := api.Mutation{Operation: "move", ID: smallID, IfRevision: 3, Destination: "project/moved.md"}
	moved, e := s.Mutate(ctx, "host", "move-small", moveSmall)
	if e != nil {
		t.Fatal(e)
	}
	small = append(small, small[3])
	before, e := s.History(ctx, "", id, 200, "")
	if e != nil {
		t.Fatal(e)
	}
	downgradeToSchemaTwo(t, s)
	if _, e = s.db.Exec("VACUUM"); e != nil {
		t.Fatal(e)
	}
	s.Close()
	legacySize := fileSize(t, path)

	s, e = Open(Config{Path: path, MinFreeBytes: 1})
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var version, legacy int
	if e = s.db.QueryRow("PRAGMA user_version").Scan(&version); e != nil || version != 3 {
		t.Fatalf("schema %d %v", version, e)
	}
	if e = s.db.QueryRow("SELECT count(*) FROM revisions WHERE body IS NULL OR encoding IS NULL").Scan(&legacy); e != nil || legacy != 0 {
		t.Fatalf("unconverted rows %d %v", legacy, e)
	}
	requireRevisions(t, s, id, want)
	requireRevisions(t, s, smallID, small)
	after, e := s.History(ctx, "", id, 200, "")
	if e != nil {
		t.Fatal(e)
	}
	b1, _ := json.Marshal(before.Documents)
	b2, _ := json.Marshal(after.Documents)
	if string(b1) != string(b2) {
		t.Fatal("history metadata changed in migration")
	}
	var copies int
	if e = s.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='search_content'").Scan(&copies); e != nil || copies != 0 {
		t.Fatalf("full-text index still stores content: %d %v", copies, e)
	}
	for _, query := range []string{strings.Fields(want[len(want)-1])[3], "moved.md", "edit 44"} {
		p, e := s.Page(ctx, api.Filter{Query: query}, true)
		if e != nil || len(p.Documents) == 0 || p.Ranking != "bm25" {
			t.Fatalf("search %q after migration %+v %v", query, p, e)
		}
	}
	got, e := s.Get(ctx, "project/small.md", "", 0)
	if e != nil || !got.Alias || got.Document.ID != smallID || got.Document.Revision != moved.Document.Revision {
		t.Fatalf("alias after migration %+v %v", got, e)
	}
	replay, e := s.Mutate(ctx, "host", "move-small", moveSmall)
	if e != nil || replay.Document.Revision != moved.Document.Revision {
		t.Fatalf("receipt replay %+v %v", replay, e)
	}
	if size := fileSize(t, path); size*4 > legacySize {
		t.Fatalf("compacted database is %d bytes, schema 2 was %d", size, legacySize)
	}

	backups, e := filepath.Glob(path + ".pre-v3.*.db")
	if e != nil || len(backups) != 1 {
		t.Fatalf("migration backup %v %v", backups, e)
	}
	backup, e := sql.Open("sqlite", backups[0])
	if e != nil {
		t.Fatal(e)
	}
	defer backup.Close()
	var raw string
	if e = backup.QueryRow("PRAGMA user_version").Scan(&version); e != nil || version != 2 {
		t.Fatalf("backup schema %d %v", version, e)
	}
	if e = backup.QueryRow("SELECT json_extract(snapshot,'$.content') FROM revisions WHERE id=? AND revision=7", id).Scan(&raw); e != nil || raw != want[7] {
		t.Fatalf("backup lost schema 2 content: %v", e)
	}

	// Writes continue on the converted chain.
	next := edit(want[len(want)-1], 99)
	if _, e = s.Mutate(ctx, "host", "after-migration", api.Mutation{Operation: "put", ID: id, IfRevision: int64(len(want) - 1), Content: &next}); e != nil {
		t.Fatal(e)
	}
	requireRevisions(t, s, id, append(want, next))
}

// schemaTwoDatabase returns the path of a closed schema 2 database holding one
// document history.
func schemaTwoDatabase(t *testing.T) (string, string, []string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v2.db")
	s, e := Open(Config{Path: path, MinFreeBytes: 1})
	if e != nil {
		t.Fatal(e)
	}
	id, want := history(t, s, "project/concurrent.md", 64<<10, 40)
	downgradeToSchemaTwo(t, s)
	s.Close()
	return path, id, want
}

func TestConcurrentOpenersUpgradeOnce(t *testing.T) {
	path, id, want := schemaTwoDatabase(t)
	// A symlinked name must share the schema lock with the real path.
	link := filepath.Join(filepath.Dir(path), "current.db")
	if e := os.Symlink(path, link); e != nil {
		t.Fatal(e)
	}
	stores := make([]*Store, 3)
	errs := make([]error, 3)
	var wg sync.WaitGroup
	for i := range stores {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := path
			if i == 1 {
				name = link
			}
			stores[i], errs[i] = Open(Config{Path: name, MinFreeBytes: 1})
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("opener %d: %v", i, e)
		}
		defer stores[i].Close()
	}
	backups, _ := filepath.Glob(path + ".pre-v3.*.db")
	if len(backups) != 1 {
		t.Fatalf("pre-migration backups %v", backups)
	}
	for _, s := range stores {
		requireRevisions(t, s, id, want)
	}
}

func TestSymlinkedOpenerUsesTheResolvedPath(t *testing.T) {
	path, id, want := schemaTwoDatabase(t)
	link := filepath.Join(t.TempDir(), "current.db")
	if e := os.Symlink(path, link); e != nil {
		t.Fatal(e)
	}
	s, e := Open(Config{Path: link, MinFreeBytes: 1})
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for pattern, n := range map[string]int{path + ".pre-v3.*.db": 1, link + ".pre-v3.*.db": 0, path + ".lock": 1, link + ".lock": 0} {
		if got, _ := filepath.Glob(pattern); len(got) != n {
			t.Fatalf("%s: %v", pattern, got)
		}
	}
	st, e := os.Stat(path + ".lock")
	if e != nil || st.Mode().Perm() != 0644 {
		t.Fatalf("lock mode %v %v", st.Mode(), e)
	}
	requireRevisions(t, s, id, want)
}

func TestOpenRefusesAmbiguousPaths(t *testing.T) {
	dir := t.TempDir()
	dangling := filepath.Join(dir, "dangling.db")
	if e := os.Symlink(filepath.Join(dir, "absent", "jocasta.db"), dangling); e != nil {
		t.Fatal(e)
	}
	question := filepath.Join(dir, "jocasta?archive.db")
	viaLink := filepath.Join(dir, "current.db")
	if e := os.WriteFile(question, nil, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(question, viaLink); e != nil {
		t.Fatal(e)
	}
	for path, message := range map[string]string{dangling: "dangling symlink", question: "must not contain", viaLink: "must not contain"} {
		if _, e := Open(Config{Path: path, MinFreeBytes: 1}); e == nil || !strings.Contains(e.Error(), message) {
			t.Fatalf("%s: %v", path, e)
		}
	}
	if _, e := os.Stat(filepath.Join(dir, "jocasta")); !os.IsNotExist(e) {
		t.Fatalf("a truncated DSN path was created: %v", e)
	}
}

func TestMaintenanceOpenNeverUpgrades(t *testing.T) {
	path, id, want := schemaTwoDatabase(t)
	if _, e := Open(Config{Path: path, MinFreeBytes: 1, Maintenance: true}); e == nil || !strings.Contains(e.Error(), "maintenance needs schema 3") {
		t.Fatalf("maintenance open of schema 2: %v", e)
	}
	db, e := sql.Open("sqlite", path)
	if e != nil {
		t.Fatal(e)
	}
	var version int
	if e = db.QueryRow("PRAGMA user_version").Scan(&version); e != nil || version != 2 {
		t.Fatalf("maintenance changed schema to %d %v", version, e)
	}
	db.Close()
	if backups, _ := filepath.Glob(path + ".pre-v3.*.db"); len(backups) != 0 {
		t.Fatalf("maintenance wrote a migration backup %v", backups)
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	if _, e = Open(Config{Path: missing, MinFreeBytes: 1, Maintenance: true}); e == nil {
		t.Fatal("maintenance opened a missing database")
	}
	if _, e = os.Stat(missing); !os.IsNotExist(e) {
		t.Fatalf("maintenance created %s: %v", missing, e)
	}
	// After the server upgrades, maintenance opens and reads normally.
	s, e := Open(Config{Path: path, MinFreeBytes: 1})
	if e != nil {
		t.Fatal(e)
	}
	s.Close()
	m, e := Open(Config{Path: path, MinFreeBytes: 1, Maintenance: true})
	if e != nil {
		t.Fatal(e)
	}
	defer m.Close()
	requireRevisions(t, m, id, want)
}

func TestReclaimAfterInterruptedCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reclaim.db")
	s, e := Open(Config{Path: path, MinFreeBytes: 1})
	if e != nil {
		t.Fatal(e)
	}
	// Large enough that the freed pages pass reclaim's 4 MiB floor.
	id, want := history(t, s, "project/reclaim.md", 256<<10, 40)
	legacyRevisions(t, s, "1=1")
	if _, e = s.db.Exec("VACUUM"); e != nil {
		t.Fatal(e)
	}
	// Compaction finishes, then the process stops before VACUUM.
	if n, e := s.compactRevisions(context.Background()); e != nil || n != 40 {
		t.Fatalf("compaction %d %v", n, e)
	}
	var free int
	if e = s.db.QueryRow("PRAGMA freelist_count").Scan(&free); e != nil || free == 0 {
		t.Fatalf("expected free pages before restart: %d %v", free, e)
	}
	s.Close()
	// Without headroom to vacuum, the server still starts and defers.
	s, e = Open(Config{Path: path, MinFreeBytes: 1 << 60})
	if e != nil {
		t.Fatalf("deferred reclamation blocked startup: %v", e)
	}
	requireRevisions(t, s, id, want)
	s.Close()
	s, e = Open(Config{Path: path, MinFreeBytes: 1})
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = s.db.QueryRow("PRAGMA freelist_count").Scan(&free); e != nil || free != 0 {
		t.Fatalf("restart left %d free pages: %v", free, e)
	}
	requireRevisions(t, s, id, want)
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	var size int64
	for _, p := range []string{path, path + "-wal"} {
		if st, e := os.Stat(p); e == nil {
			size += st.Size()
		}
	}
	return size
}
