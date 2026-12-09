package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/iryzhkov/jocasta/pkg/api"
	"github.com/klauspost/compress/zstd"
)

// Revision storage (schema 3).
//
// Each revisions row keeps the revision's metadata as JSON in snapshot, with
// the content left out, and the content itself in body, zstd-compressed.
// Revisions 1, 1+K, 1+2K, ... (K = revisionKeyframeInterval) are keyframes,
// compressed on their own. Every other revision is compressed with the content
// of the revision immediately before it as a raw zstd dictionary, so the row
// holds little more than the edit. Reading revision N decodes forward from the
// nearest keyframe at or below N: at most K-1 delta steps.
//
// Rows written by schema 2 binaries have a NULL encoding and body and keep the
// full content inside snapshot. They stay readable as self-contained bases, so
// a partially converted history reads correctly; Open converts them in bounded
// batches. Every decoded revision is checked against its recorded content hash.
const (
	revisionKeyframeInterval = 32
	encodingKeyframe         = 1
	encodingDelta            = 2
	deltaDictionaryID        = 1
	compactBatchRows         = 128
)

// deltaEligible reports whether revision is stored as a delta against
// revision-1 rather than as a keyframe.
func deltaEligible(revision int64) bool {
	return revision > 1 && (revision-1)%revisionKeyframeInterval != 0
}

// window covers the dictionary and the content, so a delta can reference any
// byte of the previous revision.
func window(size int) int {
	w := 1 << 20
	for w < size && w < zstd.MaxWindowSize {
		w <<= 1
	}
	return w
}

// encodeRevisionBody compresses content, against previous when it is non-nil
// and non-empty. It returns the encoding that decodeRevisionBody needs.
func encodeRevisionBody(content string, previous *string) (int, []byte, error) {
	encoding, size := encodingKeyframe, len(content)
	opts := []zstd.EOption{
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderLevel(zstd.SpeedBetterCompression),
		zstd.WithEncoderCRC(true),
		zstd.WithSingleSegment(false),
	}
	if previous != nil && len(*previous) > 0 {
		encoding = encodingDelta
		size += len(*previous)
		opts = append(opts, zstd.WithEncoderDictRaw(deltaDictionaryID, []byte(*previous)))
	}
	opts = append(opts, zstd.WithWindowSize(window(size)))
	encoder, err := zstd.NewWriter(nil, opts...)
	if err != nil {
		return 0, nil, err
	}
	defer encoder.Close()
	return encoding, encoder.EncodeAll([]byte(content), nil), nil
}

func decodeRevisionBody(encoding int64, body []byte, previous string) (string, error) {
	opts := []zstd.DOption{zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(zstd.MaxWindowSize)}
	switch encoding {
	case encodingKeyframe:
	case encodingDelta:
		if previous == "" {
			return "", errors.New("delta revision has no base content")
		}
		opts = append(opts, zstd.WithDecoderDictRaw(deltaDictionaryID, []byte(previous)))
	default:
		return "", fmt.Errorf("unknown revision encoding %d", encoding)
	}
	decoder, err := zstd.NewReader(nil, opts...)
	if err != nil {
		return "", err
	}
	defer decoder.Close()
	out, err := decoder.DecodeAll(body, nil)
	return string(out), err
}

// encodeRevision returns the stored form of d. prior is the content of
// revision d.Revision-1, or nil when it is unavailable; it is used only when
// d.Revision is not a keyframe.
func encodeRevision(d api.Document, prior *string) (string, int, []byte, error) {
	if !deltaEligible(d.Revision) {
		prior = nil
	}
	encoding, body, err := encodeRevisionBody(d.Content, prior)
	if err != nil {
		return "", 0, nil, err
	}
	d.Content = ""
	meta, err := json.Marshal(d)
	return string(meta), encoding, body, err
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertRevision(ctx context.Context, tx execer, d api.Document, prior *string) error {
	meta, encoding, body, err := encodeRevision(d, prior)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO revisions(id,revision,snapshot,encoding,body) VALUES(?,?,?,?,?)", d.ID, d.Revision, meta, encoding, body)
	return err
}

type revisionStep struct {
	revision int64
	meta     string
	encoding sql.NullInt64
	body     []byte
}

// loadRevision reconstructs one revision with its full content.
func loadRevision(ctx context.Context, q querier, id string, revision int64) (api.Document, error) {
	var d api.Document
	rows, err := q.QueryContext(ctx, "SELECT revision,snapshot,encoding,body FROM revisions WHERE id=? AND revision<=? ORDER BY revision DESC", id, revision)
	if err != nil {
		return d, err
	}
	var chain []revisionStep
	for rows.Next() {
		var s revisionStep
		if err = rows.Scan(&s.revision, &s.meta, &s.encoding, &s.body); err != nil {
			rows.Close()
			return d, err
		}
		if (len(chain) == 0 && s.revision != revision) || (len(chain) > 0 && s.revision != chain[len(chain)-1].revision-1) {
			break
		}
		chain = append(chain, s)
		if !s.encoding.Valid || s.encoding.Int64 != encodingDelta {
			break
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return d, err
	}
	if len(chain) == 0 {
		return d, notFound(sql.ErrNoRows)
	}
	base := chain[len(chain)-1]
	if base.encoding.Valid && base.encoding.Int64 == encodingDelta {
		return d, fmt.Errorf("revision %s@%d: delta chain has no base", id, revision)
	}
	var content string
	for i := len(chain) - 1; i >= 0; i-- {
		s := chain[i]
		if !s.encoding.Valid {
			var legacy api.Document
			if err = json.Unmarshal([]byte(s.meta), &legacy); err != nil {
				return d, err
			}
			content = legacy.Content
			continue
		}
		if content, err = decodeRevisionBody(s.encoding.Int64, s.body, content); err != nil {
			return d, fmt.Errorf("revision %s@%d: %w", id, s.revision, err)
		}
	}
	if err = json.Unmarshal([]byte(chain[0].meta), &d); err != nil {
		return d, err
	}
	d.Content = content
	if d.ContentHash != "" && Hash(content) != d.ContentHash {
		return api.Document{}, fmt.Errorf("revision %s@%d: content does not match its recorded hash", id, revision)
	}
	return d, nil
}

type revisionKey struct {
	id       string
	revision int64
}

// compactRevisions converts schema 2 rows in bounded transactions. It is safe
// to interrupt: each converted row is self-consistent and unconverted rows stay
// readable, so the next Open continues where this one stopped.
func (s *Store) compactRevisions(ctx context.Context) (int, error) {
	total := 0
	var last revisionKey
	var lastContent string
	for {
		n, err := s.compactRevisionBatch(ctx, &last, &lastContent)
		if total/2048 != (total+n)/2048 {
			log.Printf("revision compaction: %d revisions converted", total+n)
		}
		total += n
		if err != nil || n == 0 {
			return total, err
		}
	}
}

func (s *Store) compactRevisionBatch(ctx context.Context, last *revisionKey, lastContent *string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE state SET generation=generation WHERE singleton=1"); err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id,revision FROM revisions WHERE body IS NULL ORDER BY id,revision LIMIT ?", compactBatchRows)
	if err != nil {
		return 0, err
	}
	var keys []revisionKey
	for rows.Next() {
		var k revisionKey
		if err = rows.Scan(&k.id, &k.revision); err != nil {
			rows.Close()
			return 0, err
		}
		keys = append(keys, k)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(keys) == 0 {
		return 0, err
	}
	for _, k := range keys {
		d, err := loadRevision(ctx, tx, k.id, k.revision)
		if err != nil {
			return 0, err
		}
		var prior *string
		if deltaEligible(k.revision) {
			if *last == (revisionKey{k.id, k.revision - 1}) {
				prior = lastContent
			} else if p, e := loadRevision(ctx, tx, k.id, k.revision-1); e == nil {
				prior = &p.Content
			} else if apiErr := new(api.Error); !errors.As(e, &apiErr) || apiErr.Code != "not_found" {
				return 0, e
			}
		}
		meta, encoding, body, err := encodeRevision(d, prior)
		if err != nil {
			return 0, err
		}
		base := ""
		if prior != nil {
			base = *prior
		}
		if check, e := decodeRevisionBody(int64(encoding), body, base); e != nil || check != d.Content {
			return 0, fmt.Errorf("revision %s@%d: compact form does not round-trip: %v", k.id, k.revision, e)
		}
		if _, err = tx.ExecContext(ctx, "UPDATE revisions SET snapshot=?,encoding=?,body=? WHERE id=? AND revision=?", meta, encoding, body, k.id, k.revision); err != nil {
			return 0, err
		}
		*last, *lastContent = k, d.Content
	}
	return len(keys), tx.Commit()
}
