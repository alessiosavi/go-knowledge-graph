package conversation

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	sqliteReaders       = 4
	sqliteApplicationID = 0x474b4701 // GKG followed by the application format byte.
)

var (
	//go:embed migrations/*.sql
	sqliteMigrations embed.FS
	_                ConversationStore = (*SQLite)(nil)
)

type SQLiteOptions struct {
	Path string
	// ExistingOnly prevents operator commands from creating an empty store
	// when the configured database path is wrong.
	ExistingOnly            bool
	Retention, CreateWindow time.Duration
	MaxBytes, MinFreeBytes  int64
	// ReplayMaxBytes limits encoded replay payloads and row overhead.
	// It defaults to 64 MiB.
	ReplayMaxBytes int64
	Now            func() time.Time
	FreeBytes      func(path string) (int64, error)
}

// SQLite stores conversation state in one WAL database. The writer pool has
// one connection. Readers use their own bounded, read-only pool.
type SQLite struct {
	writer, readers *sql.DB
	opts            SQLiteOptions

	cacheMu           sync.Mutex
	cacheInvalidators []func(string)
}

func OpenSQLite(ctx context.Context, opts SQLiteOptions) (*SQLite, error) {
	if opts.Path == "" {
		return nil, errors.New("conversation database path is required")
	}
	path, err := filepath.Abs(opts.Path)
	if err != nil {
		return nil, err
	}
	opts.Path = path
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.FreeBytes == nil {
		opts.FreeBytes = filesystemFreeBytes
	}
	if opts.Retention <= 0 {
		opts.Retention = DefaultRetention
	}
	if opts.CreateWindow <= 0 {
		opts.CreateWindow = 65 * time.Second
	}
	if opts.ReplayMaxBytes <= 0 {
		opts.ReplayMaxBytes = 64 << 20
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = math.MaxInt64
	}
	empty, err := prepareSQLiteFile(path, opts.ExistingOnly)
	if err != nil {
		return nil, fmt.Errorf("prepare conversation database: %w", err)
	}
	files, err := sqliteMigrations.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	// Even closing a read/write connection can checkpoint a WAL. Refuse
	// unrecognized databases before opening any read/write connection.
	source, _, err := openSQLiteSource(ctx, path, len(files), empty)
	if err != nil {
		return nil, fmt.Errorf("validate conversation database: %w", err)
	}
	if err := source.Close(); err != nil {
		return nil, err
	}

	writer, err := openSQLitePool(path, "rw", 1, "foreign_keys(1)", "secure_delete(1)", "wal_autocheckpoint(1000)", "synchronous(FULL)")
	if err != nil {
		return nil, err
	}
	if err := migrateSQLite(ctx, writer, files, empty); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("initialize conversation database: %w", err)
	}
	readers, err := openSQLitePool(path, "ro", sqliteReaders)
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	return &SQLite{writer: writer, readers: readers, opts: opts}, nil
}

func prepareSQLiteFile(path string, existingOnly bool) (bool, error) {
	file, err := os.Lstat(path)
	if err == nil {
		if !file.Mode().IsRegular() {
			return false, fmt.Errorf("%s is not a regular file", path)
		}
		return !existingOnly && file.Size() == 0, nil
	}
	if existingOnly || !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, err
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return prepareSQLiteFile(path, true)
	}
	if err != nil {
		return false, err
	}
	return true, out.Close()
}

func openSQLitePool(path, mode string, connections int, pragmas ...string) (*sql.DB, error) {
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	query := url.Values{"mode": {mode}, "_pragma": {"busy_timeout(250)"}}
	for _, pragma := range pragmas {
		query.Add("_pragma", pragma)
	}
	if mode == "rw" {
		query.Set("_txlock", "immediate")
	}
	uri.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(connections)
	db.SetMaxIdleConns(connections)
	return db, nil
}

func openSQLiteSource(ctx context.Context, path string, supported int, empty bool) (*sql.DB, int, error) {
	db, err := openSQLitePool(path, "ro", 1)
	if err != nil {
		return nil, 0, err
	}
	version, err := sqliteSchemaVersion(ctx, db, supported, empty)
	if err != nil {
		_ = db.Close()
		return nil, 0, err
	}
	return db, version, nil
}

func sqliteSchemaVersion(ctx context.Context, db sqliteQueryer, supported int, allowEmpty bool) (int, error) {
	var application, version int
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&application); err != nil {
		return 0, err
	}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, err
	}
	if application != sqliteApplicationID && !(allowEmpty && application == 0 && version == 0) {
		return 0, fmt.Errorf("unexpected SQLite application ID %#x (expected gkg %#x)", application, sqliteApplicationID)
	}
	if version > supported {
		return 0, fmt.Errorf("schema version %d exceeds supported version %d", version, supported)
	}
	if version < 0 {
		return 0, fmt.Errorf("invalid schema version %d", version)
	}
	return version, nil
}

func migrateSQLite(ctx context.Context, db *sql.DB, files []fs.DirEntry, empty bool) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	version, err := sqliteSchemaVersion(ctx, conn, len(files), empty)
	if err != nil {
		return err
	}
	if version == 0 {
		if err := initializeSQLiteHeader(ctx, conn, empty); err != nil {
			return err
		}
	}

	err = sqliteTransaction(ctx, conn, func(tx *sql.Tx) error {
		version, err := sqliteSchemaVersion(ctx, tx, len(files), false)
		if err != nil {
			return err
		}
		for i, file := range files {
			next := i + 1
			if !strings.HasPrefix(file.Name(), fmt.Sprintf("%03d_", next)) {
				return fmt.Errorf("migration %q is out of sequence", file.Name())
			}
			if next <= version {
				continue
			}
			script, err := sqliteMigrations.ReadFile("migrations/" + file.Name())
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(script)); err != nil {
				return fmt.Errorf("migration %s: %w", file.Name(), err)
			}
			if _, err := tx.ExecContext(ctx, "PRAGMA user_version = "+strconv.Itoa(next)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	var journal string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil {
		return err
	}
	if journal != "wal" {
		return fmt.Errorf("could not enable WAL, journal mode is %q", journal)
	}
	return nil
}

func initializeSQLiteHeader(ctx context.Context, conn *sql.Conn, empty bool) error {
	var hasSchema bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema)").Scan(&hasSchema); err != nil {
		return err
	}
	if hasSchema {
		// An existing, identified v0 store can still run the numbered migrations.
		if empty {
			return errors.New("uninitialized SQLite database already has a schema")
		}
		return nil
	}
	if empty {
		// Stamp first, so an interruption leaves an identified database that
		// can finish initialization on retry.
		if _, err := conn.ExecContext(ctx, "PRAGMA application_id = "+strconv.Itoa(sqliteApplicationID)); err != nil {
			return err
		}
	}
	var autoVacuum int
	if err := conn.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		return err
	}
	if autoVacuum == 2 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
		return err
	}
	// SQLite has a header page after stamping, so apply the setting to
	// the otherwise empty database before the first migration.
	_, err := conn.ExecContext(ctx, "VACUUM")
	return err
}

type sqliteBeginner interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

func sqliteTransaction(ctx context.Context, db sqliteBeginner, run func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) Close() error {
	return errors.Join(s.readers.Close(), s.writer.Close())
}

type sqliteQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type sqliteConversation struct {
	Head
	Principal
}

func (c sqliteConversation) access() Access {
	return Access{Principal: c.Principal, Domain: c.Domain}
}

const sqliteHeadQuery = `SELECT c.id, c.domain, c.user_key, c.revision, c.caller_source, c.caller_name
	FROM responses r JOIN conversations c ON c.id = r.conversation_id WHERE r.id = ? AND c.last_used_at > ?`

func (s *SQLite) lookup(ctx context.Context, db sqliteQueryer, access Access, id string, now time.Time) (sqliteConversation, error) {
	var c sqliteConversation
	err := db.QueryRowContext(ctx, sqliteHeadQuery, id, now.Add(-s.opts.Retention).UnixNano()).
		Scan(&c.ConversationID, &c.Domain, &c.User, &c.Revision, &c.Source, &c.Name)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !matches(access, c.access())) {
		return sqliteConversation{}, ErrNotFound
	}
	return c, err
}

func (s *SQLite) Head(ctx context.Context, access Access, id string) (Head, error) {
	c, err := s.lookup(ctx, s.readers, access, id, s.opts.Now())
	return c.Head, err
}

type sqliteMetadata struct {
	StartedAt, CreatedAt                                      time.Time
	Model, InstructionsMode, InstructionsSHA256, Instructions string
}

type sqlitePayload struct {
	metadata, rendered, turn, scope, checkpoint []byte
}

func encodeSQLiteRecord(rec ResponseRecord) (sqlitePayload, error) {
	var p sqlitePayload
	p.rendered = rec.Rendered
	metadata := sqliteMetadata{rec.StartedAt, rec.CreatedAt, rec.Model, rec.InstructionsMode, rec.InstructionsSHA256, rec.Instructions}
	for _, field := range []struct {
		dst   *[]byte
		value any
	}{{&p.metadata, metadata}, {&p.turn, rec.Turn}, {&p.scope, rec.AuthorizationScope}} {
		b, err := json.Marshal(field.value)
		if err != nil {
			return sqlitePayload{}, err
		}
		*field.dst = b
	}
	if rec.Checkpoint != nil {
		b, err := json.Marshal(rec.Checkpoint)
		if err != nil {
			return sqlitePayload{}, err
		}
		p.checkpoint = b
	}
	return p, nil
}

func (p sqlitePayload) bytes() int64 {
	return int64(len(p.metadata)) + int64(len(p.rendered)) + int64(len(p.turn)) + int64(len(p.scope)) + int64(len(p.checkpoint))
}

func (s *SQLite) Get(ctx context.Context, access Access, id string) (ResponseRecord, error) {
	const query = `SELECT c.id, c.domain, c.user_key, c.caller_source, c.caller_name, r.previous_id,
		r.metadata, r.rendered, r.turn, r.authorization_scope, r.checkpoint
		FROM responses r JOIN conversations c ON c.id = r.conversation_id WHERE r.id = ? AND c.last_used_at > ?`
	var rec ResponseRecord
	var p sqlitePayload
	err := s.readers.QueryRowContext(ctx, query, id, s.opts.Now().Add(-s.opts.Retention).UnixNano()).Scan(
		&rec.ConversationID, &rec.Access.Domain, &rec.User, &rec.Access.Principal.Source, &rec.Access.Principal.Name,
		&rec.PreviousID, &p.metadata, &p.rendered, &p.turn, &p.scope, &p.checkpoint)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !matches(access, rec.Access)) {
		return ResponseRecord{}, ErrNotFound
	}
	if err != nil {
		return ResponseRecord{}, err
	}
	var metadata sqliteMetadata
	for _, field := range []struct {
		src []byte
		dst any
	}{{p.metadata, &metadata}, {p.turn, &rec.Turn}, {p.scope, &rec.AuthorizationScope}, {p.checkpoint, &rec.Checkpoint}} {
		if field.src != nil {
			if err := json.Unmarshal(field.src, field.dst); err != nil {
				return ResponseRecord{}, err
			}
		}
	}
	rec.ID, rec.Rendered = id, p.rendered
	rec.CreatedAt, rec.StartedAt = metadata.CreatedAt, metadata.StartedAt
	rec.Model, rec.InstructionsMode = metadata.Model, metadata.InstructionsMode
	rec.InstructionsSHA256, rec.Instructions = metadata.InstructionsSHA256, metadata.Instructions
	rec.Bytes = recordBytes(rec)
	return rec, nil
}

func sqliteErrorCode(err error) int {
	var failure *sqlite.Error
	if errors.As(err, &failure) {
		return failure.Code()
	}
	return 0
}

func sqliteCapacity(err error) error {
	if sqliteErrorCode(err)&0xff == sqlite3.SQLITE_FULL {
		return fmt.Errorf("%w: %w", ErrCapacity, err)
	}
	return err
}
