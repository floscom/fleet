package board

// Files on the board: what a task needs and what came of it, kept with the
// board so that whoever takes the work up next has them, on any machine.
// They are stored in pieces in the board's database, and come and go a
// piece per request (BoardFileRequest), as every request fits one frame.

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	fleetv1 "fleet/gen/fleetv1"
)

const (
	// MaxFile is the largest file the board keeps.
	MaxFile = 100 << 20
	// FilePiece is what clients send of a file at once, maxPiece the most
	// taken.
	FilePiece = 1 << 20
	maxPiece  = 2 << 20
	// maxFiles caps the files one list brings.
	maxFiles = 500
	// staleUpload is how long after its start a file that never got all
	// its pieces, or was never posted, is dropped.
	staleUpload = time.Hour
)

const fileSchema = `
-- published: all of it is there and it is in its place; before, it is an
-- upload on its way, which no list shows.
CREATE TABLE IF NOT EXISTS files (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	size INTEGER NOT NULL,
	received INTEGER NOT NULL,
	published INTEGER NOT NULL DEFAULT 0,
	project TEXT NOT NULL,      -- '' while it waits for a post
	thread INTEGER NOT NULL,    -- 0 for a file of the project
	author TEXT NOT NULL,       -- fleetv1.BoardActor as JSON
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS files_thread ON files(thread, project);
CREATE TABLE IF NOT EXISTS pieces (
	file INTEGER NOT NULL REFERENCES files(id) ON DELETE CASCADE,
	start INTEGER NOT NULL,
	data BLOB NOT NULL,
	PRIMARY KEY (file, start)
);
`

// CheckFileName turns down what is no plain file name: it is used as one
// where the file is fetched.
func CheckFileName(name string) error {
	switch {
	case name == "" || name == "." || name == "..":
		return errf(Invalid, "%q is no file name", name)
	case len(name) > 200 || !utf8.ValidString(name):
		return errf(Invalid, "a file name is at most 200 bytes of UTF-8")
	case strings.ContainsAny(name, "/\\") || strings.ContainsFunc(name, unicode.IsControl):
		return errf(Invalid, "%q is no file name: no slashes or control characters", name)
	}
	return nil
}

// FileSize says n bytes in a word: "1.4 MB".
func FileSize(n uint64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

const fileCols = "id, name, size, project, thread, author, created_at"

// filesOf reads the files a condition finds.
func filesOf(q querier, where string, args ...any) ([]*fleetv1.BoardFile, error) {
	rows, err := q.Query("SELECT "+fileCols+" FROM files WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fleetv1.BoardFile
	for rows.Next() {
		var author string
		f := &fleetv1.BoardFile{}
		if err := rows.Scan(&f.Id, &f.Name, &f.Size, &f.Project, &f.Thread, &author, &f.CreatedAtMs); err != nil {
			return nil, err
		}
		f.Author = actorOf(author)
		out = append(out, f)
	}
	return out, rows.Err()
}

// fileOf reads the file id, which is in its place.
func fileOf(q querier, id uint32) (*fleetv1.BoardFile, error) {
	list, err := filesOf(q, "id = ? AND published = 1", id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errf(NotFound, "no file f%d on the board", id)
	}
	return list[0], nil
}

// filesFor are the files the thread th can use: its own, then those of the
// tasks it needs, then its project's.
func filesFor(q querier, th *fleetv1.BoardThread) ([]*fleetv1.BoardFile, error) {
	out, err := filesOf(q, "published = 1 AND thread = ? ORDER BY name, id", th.GetId())
	if err != nil {
		return nil, err
	}
	for _, n := range th.GetTask().GetNeeds() {
		list, err := filesOf(q, "published = 1 AND thread = ? ORDER BY name, id", n)
		if err != nil {
			return nil, err
		}
		out = append(out, list...)
	}
	list, err := filesOf(q, "published = 1 AND thread = 0 AND project = ? ORDER BY name, id", th.GetProject())
	if err != nil {
		return nil, err
	}
	return append(out, list...), nil
}

func (s *Store) fileOp(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.BoardFileRequest) (*fleetv1.BoardResponse, error) {
	switch r.GetAction() {
	case fleetv1.BoardFileAction_BOARD_FILE_ACTION_LIST:
		return s.listFiles(r)
	case fleetv1.BoardFileAction_BOARD_FILE_ACTION_PUT:
		return s.putFile(ctx, a, r)
	case fleetv1.BoardFileAction_BOARD_FILE_ACTION_GET:
		return s.getFile(r)
	case fleetv1.BoardFileAction_BOARD_FILE_ACTION_REMOVE:
		return s.removeFile(ctx, a, r.GetId())
	}
	return nil, errf(Invalid, "this board does not know what to do with the file (is its machine's fleet older?)")
}

func (s *Store) listFiles(r *fleetv1.BoardFileRequest) (*fleetv1.BoardResponse, error) {
	if r.GetThread() != 0 {
		id, err := threadID(s.db, r.GetThread())
		if err != nil {
			return nil, err
		}
		th, err := threadOf(s.db, id)
		if err != nil {
			return nil, err
		}
		list, err := filesFor(s.db, th)
		return &fleetv1.BoardResponse{Files: list}, err
	}
	where, args, err := inProject(r.GetProject())
	if err != nil {
		return nil, err
	}
	// The condition is one on messages m, of which only the project counts.
	list, err := filesOf(s.db, "published = 1 AND EXISTS (SELECT 1 FROM (SELECT files.project AS project) m WHERE "+where+") ORDER BY id DESC LIMIT ?", append(args, maxFiles+1)...)
	resp := &fleetv1.BoardResponse{Files: list}
	if len(list) > maxFiles {
		resp.Files, resp.More = list[:maxFiles], true
	}
	return resp, err
}

func (s *Store) getFile(r *fleetv1.BoardFileRequest) (*fleetv1.BoardResponse, error) {
	f, err := fileOf(s.db, r.GetId())
	if err != nil {
		return nil, err
	}
	resp := &fleetv1.BoardResponse{Files: []*fleetv1.BoardFile{f}}
	if r.GetOffset() >= f.GetSize() {
		return resp, nil
	}
	err = s.db.QueryRow("SELECT data FROM pieces WHERE file = ? AND start = ?", f.Id, r.GetOffset()).Scan(&resp.Data)
	return resp, notFound(err, errf(Invalid, "no piece of f%d starts at %d: read it from 0, each piece after the one before", f.Id, r.GetOffset()))
}

// placeFile finds where a new file goes: a thread and its project, a project,
// or neither.
func placeFile(q querier, project string, thread uint32) (string, uint32, error) {
	switch {
	case thread != 0:
		id, err := threadID(q, thread)
		if err != nil {
			return "", 0, err
		}
		err = q.QueryRow("SELECT project FROM messages WHERE id = ?", id).Scan(&project)
		return project, id, err
	case project != "":
		return project, 0, checkProject(project)
	}
	return "", 0, nil
}

// putFile takes a piece of a new file, and puts it in its place with the
// last one. Pieces change nothing others see, so they wake nobody.
func (s *Store) putFile(ctx context.Context, a *fleetv1.BoardActor, r *fleetv1.BoardFileRequest) (*fleetv1.BoardResponse, error) {
	data := r.GetData()
	if len(data) > maxPiece {
		return nil, errf(Invalid, "a piece of a file is at most %s", FileSize(maxPiece))
	}
	t, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer t.Rollback() // no-op once committed
	now := s.now().UnixMilli()
	id := r.GetId()
	if id == 0 {
		if err := CheckFileName(r.GetName()); err != nil {
			return nil, err
		}
		if r.GetSize() > MaxFile {
			return nil, errf(Invalid, "%s is %s, the board keeps files of at most %s", r.GetName(), FileSize(r.GetSize()), FileSize(MaxFile))
		}
		project, thread, err := placeFile(t, r.GetProject(), r.GetThread())
		if err != nil {
			return nil, err
		}
		if _, err := t.Exec("DELETE FROM files WHERE published = 0 AND created_at < ?", now-staleUpload.Milliseconds()); err != nil {
			return nil, err
		}
		err = t.QueryRow(`INSERT INTO files (name, size, received, project, thread, author, created_at) VALUES (?, ?, 0, ?, ?, ?, ?) RETURNING id`,
			r.GetName(), r.GetSize(), project, thread, marshal(brief(a)), now).Scan(&id)
		if err != nil {
			return nil, err
		}
	}
	var (
		size, received uint64
		published      bool
		author         string
	)
	f := &fleetv1.BoardFile{Id: id}
	err = t.QueryRow("SELECT name, size, received, published, project, thread, author, created_at FROM files WHERE id = ?", id).
		Scan(&f.Name, &size, &received, &published, &f.Project, &f.Thread, &author, &f.CreatedAtMs)
	if err != nil {
		return nil, notFound(err, errf(NotFound, "the upload of f%d was given up: add the file again", id))
	}
	f.Size, f.Author = size, actorOf(author)
	if !same(f.Author, a) {
		return nil, errf(Denied, "f%d is added by %s", id, ActorName(f.Author))
	}
	end := r.GetOffset() + uint64(len(data))
	switch {
	case r.GetId() != 0 && len(data) > 0 && end <= received:
		// Sent again: it is there.
	case r.GetOffset() != received || end > size || len(data) == 0 && size > 0:
		return nil, errf(Invalid, "f%d has %d of its %d bytes: the next piece starts there", id, received, size)
	default:
		if len(data) > 0 {
			if _, err := t.Exec("INSERT INTO pieces (file, start, data) VALUES (?, ?, ?)", id, received, data); err != nil {
				return nil, err
			}
			received = end
			if _, err := t.Exec("UPDATE files SET received = ? WHERE id = ?", received, id); err != nil {
				return nil, err
			}
		}
	}
	if err := t.Commit(); err != nil {
		return nil, err
	}
	resp := &fleetv1.BoardResponse{Files: []*fleetv1.BoardFile{f}}
	if published || received < size || f.Project == "" {
		return resp, nil
	}
	return resp, s.write(ctx, func(x *tx) error {
		if err := x.openProject(f.Project); err != nil {
			return err
		}
		old, err := x.publish(f)
		if err != nil || f.Thread == 0 {
			return err
		}
		th, err := threadOf(x, f.Thread)
		if err != nil {
			return err
		}
		text := fileLine(f)
		if old != "" {
			text += ", in place of " + old
		}
		mid, err := x.add(a, f.Project, f.Thread, "file", text)
		if err != nil {
			return err
		}
		to := th.GetAuthor()
		if t := th.GetTask(); t != nil {
			to = t.GetHolder()
		}
		return x.tellPost(a, to, th, mid, ActorName(a)+" added a file to "+taskRef(th)+": "+text+"\n\nfleet board files get "+fmt.Sprintf("f%d", f.Id))
	})
}

// fileLine names a file in its thread.
func fileLine(f *fleetv1.BoardFile) string {
	return fmt.Sprintf("%s (%s, f%d)", f.GetName(), FileSize(f.GetSize()), f.GetId())
}

// publish puts the complete file f in its place, in place of those of its
// name there, which it names.
func (x *tx) publish(f *fleetv1.BoardFile) (replaced string, err error) {
	old, err := filesOf(x, "published = 1 AND thread = ? AND project = ? AND name = ? AND id <> ?", f.Thread, f.Project, f.Name, f.Id)
	if err != nil {
		return "", err
	}
	var names []string
	for _, o := range old {
		if _, err := x.Exec("DELETE FROM files WHERE id = ?", o.Id); err != nil {
			return "", err
		}
		names = append(names, fmt.Sprintf("f%d", o.Id))
	}
	_, err = x.Exec("UPDATE files SET published = 1, project = ?, thread = ? WHERE id = ?", f.Project, f.Thread, f.Id)
	return strings.Join(names, " "), err
}

// attach puts the files ids, which a added without a place, into thread,
// and returns the lines naming them.
func (x *tx) attach(a *fleetv1.BoardActor, project string, thread uint32, ids []uint32) (string, error) {
	var lines []string
	for _, id := range ids {
		f := &fleetv1.BoardFile{Id: id, Project: project, Thread: thread}
		var author string
		err := x.QueryRow("SELECT name, size, author FROM files WHERE id = ? AND published = 0 AND project = '' AND received = size", id).Scan(&f.Name, &f.Size, &author)
		if err != nil {
			return "", notFound(err, errf(Invalid, "f%d is no finished upload that waits for a post", id))
		}
		if !same(actorOf(author), a) {
			return "", errf(Denied, "f%d is added by %s", id, ActorName(actorOf(author)))
		}
		if _, err := x.publish(f); err != nil {
			return "", err
		}
		lines = append(lines, fileLine(f))
	}
	return strings.Join(lines, "\n"), nil
}

// attachNote attaches files to a new thread or reply and says so in the
// thread.
func (x *tx) attachNote(a *fleetv1.BoardActor, project string, thread uint32, ids []uint32) error {
	if len(ids) == 0 {
		return nil
	}
	lines, err := x.attach(a, project, thread, ids)
	if err != nil {
		return err
	}
	_, err = x.add(a, project, thread, "file", lines)
	return err
}

func (s *Store) removeFile(ctx context.Context, a *fleetv1.BoardActor, id uint32) (*fleetv1.BoardResponse, error) {
	resp := &fleetv1.BoardResponse{}
	err := s.write(ctx, func(x *tx) error {
		f, err := fileOf(x, id)
		if err != nil {
			return err
		}
		if !person(a) && !same(f.Author, a) {
			return errf(Denied, "f%d was added by %s: only they and people remove it (a file of the same name replaces it)", id, ActorName(f.Author))
		}
		if _, err := x.Exec("DELETE FROM files WHERE id = ?", id); err != nil {
			return err
		}
		resp.Files = []*fleetv1.BoardFile{f}
		if f.Thread != 0 {
			_, err = x.add(a, f.Project, f.Thread, "file_removed", fileLine(f))
		}
		return err
	})
	return resp, err
}
