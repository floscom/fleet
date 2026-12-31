// Package board keeps the fleet's board: projects with threads of messages
// in them, some of the threads tasks that agents and people claim, work on
// and complete. One machine of the fleet keeps it, in a SQLite file; the
// daemons of the others pass their requests on to it (daemon/board.go,
// web/board.go).
//
// Everything that happens to a task is a message in its thread, so a
// thread is its whole history and the newest message id a cursor to wait
// from. What agents must hear of (a comment on the task they hold, the
// outcome of one they made) is written to the news table in the same
// transaction and handed to their machine's daemon with its next sync
// (SyncBoardRequest), which every daemon keeps open, as are the tasks to
// start an agent for.
package board

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite" // the database/sql driver "sqlite", without cgo

	fleetv1 "fleet/gen/fleetv1"
)

// Kind says what is wrong with a request.
type Kind int

const (
	Invalid Kind = iota
	NotFound
	Denied
)

// Error is a request the board turns down, with why in words for the one
// who asked.
type Error struct {
	Kind Kind
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func errf(k Kind, format string, a ...any) error {
	return &Error{Kind: k, Msg: fmt.Sprintf(format, a...)}
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS projects (
	name TEXT PRIMARY KEY,
	about TEXT NOT NULL DEFAULT '',
	archived INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
) WITHOUT ROWID;
-- A thread is its first message (thread = id) and what came after it.
-- kind is "post", or what happened to the task.
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	thread INTEGER NOT NULL,
	project TEXT NOT NULL REFERENCES projects(name),
	kind TEXT NOT NULL,
	author TEXT NOT NULL,       -- fleetv1.BoardActor as JSON
	author_agent TEXT NOT NULL, -- its agent id, '' for a person
	text TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	edited_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS messages_thread ON messages(thread, id);
CREATE INDEX IF NOT EXISTS messages_project ON messages(project, id);
CREATE TABLE IF NOT EXISTS tasks (
	id INTEGER PRIMARY KEY REFERENCES messages(id),
	state TEXT NOT NULL,
	detail TEXT NOT NULL,       -- the result, the reason or the question
	holder TEXT NOT NULL,       -- BoardActor as JSON, '' for none
	holder_read INTEGER NOT NULL, -- the last message its holder has read
	claimed_at INTEGER NOT NULL,
	done_at INTEGER NOT NULL,
	assignee TEXT NOT NULL,     -- BoardTarget as JSON, '' for anyone
	start TEXT NOT NULL,        -- BoardStart as JSON
	start_state INTEGER NOT NULL,
	start_at INTEGER NOT NULL,
	start_detail TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS tasks_state ON tasks(state);
CREATE TABLE IF NOT EXISTS needs (task INTEGER NOT NULL, needs INTEGER NOT NULL, PRIMARY KEY (task, needs)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS needs_needs ON needs(needs);
CREATE TABLE IF NOT EXISTS machines (id TEXT PRIMARY KEY, data TEXT NOT NULL) WITHOUT ROWID; -- BoardMachine as JSON
CREATE TABLE IF NOT EXISTS news (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	machine TEXT NOT NULL,
	agent TEXT NOT NULL,
	thread INTEGER NOT NULL,
	message INTEGER NOT NULL,   -- the post it tells of, or 0
	text TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	sent_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS news_machine ON news(machine);
`

// version is the schema's; a board of a newer fleet is not opened.
const version = 1

// machine is a fleet machine that takes part, as its daemon last told.
type machine struct {
	*fleetv1.BoardMachine
	seen time.Time // zero: not since this daemon started
}

// Store is the board.
type Store struct {
	db    *sql.DB
	start time.Time
	now   func() time.Time

	mu       sync.Mutex
	changed  chan struct{} // closed with the next change
	rev      uint32
	since    int64
	machines map[string]*machine // by id
}

// Open opens the board at path, a new one if there is none.
func Open(path string) (*Store, error) {
	// Created here for its mode; SQLite gives its other files the same.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	// One connection: writes are short, and nothing waits holding it.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, start: time.Now(), now: time.Now, changed: make(chan struct{}), machines: map[string]*machine{}}
	if err := s.load(); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func (s *Store) load() error {
	var v int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v > version {
		return fmt.Errorf("the board was written by a newer fleet (version %d): update this one", v)
	}
	if _, err := s.db.Exec(schema + fileSchema + progressSchema + "PRAGMA user_version = " + strconv.Itoa(version)); err != nil {
		return err
	}
	if _, err := s.db.Exec("INSERT OR IGNORE INTO meta (k, v) VALUES ('rev', '1'), ('since', ?)", strconv.FormatInt(s.now().UnixMilli(), 10)); err != nil {
		return err
	}
	if err := s.db.QueryRow("SELECT CAST(v AS INTEGER) FROM meta WHERE k = 'rev'").Scan(&s.rev); err != nil {
		return err
	}
	if err := s.db.QueryRow("SELECT CAST(v AS INTEGER) FROM meta WHERE k = 'since'").Scan(&s.since); err != nil {
		return err
	}
	rows, err := s.db.Query("SELECT data FROM machines")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return err
		}
		m := &fleetv1.BoardMachine{}
		if err := unmarshal(data, m); err != nil {
			return err
		}
		s.machines[m.GetId()] = &machine{BoardMachine: m}
	}
	return rows.Err()
}

// Close closes the board's file.
func (s *Store) Close() error { return s.db.Close() }

// Since is when this machine was told to keep the board (Unix ms): of two
// that keep one, the fleet follows the one told last.
func (s *Store) Since() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.since
}

// Keep marks the board as the one to follow from now on.
func (s *Store) Keep() error {
	ms := s.now().UnixMilli()
	if _, err := s.db.Exec("UPDATE meta SET v = ? WHERE k = 'since'", strconv.FormatInt(ms, 10)); err != nil {
		return err
	}
	s.mu.Lock()
	s.since = ms
	s.mu.Unlock()
	return nil
}

// tx is a change to the board.
type tx struct {
	*sql.Tx
	s   *Store
	now int64
}

// querier is what reading needs: the database, or a transaction.
type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// write makes the changes of fn, all or, on its error, none, and wakes
// everyone who waits for one.
func (s *Store) write(ctx context.Context, fn func(*tx) error) error {
	t, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer t.Rollback() // no-op once committed
	if err := fn(&tx{Tx: t, s: s, now: s.now().UnixMilli()}); err != nil {
		return err
	}
	var rev uint32
	if err := t.QueryRow("UPDATE meta SET v = CAST(v AS INTEGER) + 1 WHERE k = 'rev' RETURNING CAST(v AS INTEGER)").Scan(&rev); err != nil {
		return err
	}
	if err := t.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	s.rev = max(s.rev, rev)
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	return nil
}

// waitFor calls try until it is done, once now and then after each change
// on the board, for at most timeout.
func (s *Store) waitFor(ctx context.Context, timeout time.Duration, try func() (done bool, err error)) error {
	expired := time.NewTimer(timeout)
	defer expired.Stop()
	for {
		s.mu.Lock()
		changed := s.changed
		s.mu.Unlock()
		if done, err := try(); done || err != nil {
			return err
		}
		select {
		case <-changed:
		case <-expired.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func marshal(m proto.Message) string {
	b, err := protojson.Marshal(m)
	if err != nil {
		return "{}" // only invalid UTF-8 fails, and texts are checked
	}
	return string(b)
}

func unmarshal(s string, m proto.Message) error {
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal([]byte(s), m)
}

// actorOf reads an actor column.
func actorOf(s string) *fleetv1.BoardActor {
	if s == "" {
		return nil
	}
	a := &fleetv1.BoardActor{}
	if unmarshal(s, a) != nil {
		return &fleetv1.BoardActor{Name: "?"}
	}
	return a
}

// notFound turns a query's sql.ErrNoRows into err.
func notFound(got error, err error) error {
	if errors.Is(got, sql.ErrNoRows) {
		return err
	}
	return got
}
