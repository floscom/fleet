package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	fleetv1 "fleet/gen/fleetv1"
	"fleet/internal/board"
	"fleet/internal/client"
)

const attachHelp = "a file to put on the board with it (repeatable)"

// fileID reads a file's id: f3 or 3.
func fileID(s string) (uint32, error) {
	n, err := strconv.ParseUint(strings.TrimPrefix(s, "f"), 10, 32)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("%q is no file on the board (f3, as fleet board files lists them)", s)
	}
	return uint32(n), nil
}

func askFile(ctx context.Context, c *client.Client, r *fleetv1.BoardFileRequest) (*fleetv1.BoardResponse, error) {
	return ask(ctx, c, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_File{File: r}})
}

// upload is a file to put on the board.
type upload struct {
	name string
	size uint64
	r    io.ReadCloser
}

// openUploads opens the files at paths, all of them before any is sent.
// "-" is stdin, which name names; name also renames a single file.
func openUploads(cmd *cobra.Command, paths []string, name string) (out []*upload, err error) {
	defer func() {
		if err != nil {
			closeUploads(out)
		}
	}()
	if name != "" && len(paths) != 1 {
		return out, errors.New("--name goes with one file")
	}
	for _, p := range paths {
		u := &upload{name: name}
		if p == "-" {
			if name == "" {
				return out, errors.New("name what comes from stdin with --name")
			}
			b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), board.MaxFile+1))
			if err != nil {
				return out, err
			}
			u.size, u.r = uint64(len(b)), io.NopCloser(strings.NewReader(string(b)))
		} else {
			f, err := os.Open(p)
			if err != nil {
				return out, err
			}
			st, err := f.Stat()
			switch {
			case err != nil:
			case st.IsDir():
				err = fmt.Errorf("%s is a folder: pack it first (tar czf %s.tar.gz %s)", p, filepath.Base(p), p)
			case !st.Mode().IsRegular():
				err = fmt.Errorf("%s is no regular file", p)
			}
			if err != nil {
				f.Close()
				return out, err
			}
			if u.name == "" {
				u.name = filepath.Base(p)
			}
			u.size, u.r = uint64(st.Size()), f
		}
		out = append(out, u)
		if err := board.CheckFileName(u.name); err != nil {
			return out, err
		}
		if u.size > board.MaxFile {
			return out, fmt.Errorf("%s is %s, the board keeps files of at most %s", u.name, board.FileSize(u.size), board.FileSize(board.MaxFile))
		}
	}
	return out, nil
}

func closeUploads(list []*upload) {
	for _, u := range list {
		u.r.Close()
	}
}

// send puts u on the board, in thread or project, or with neither to wait
// for a post.
func (u *upload) send(ctx context.Context, c *client.Client, project string, thread uint32) (*fleetv1.BoardFile, error) {
	r := &fleetv1.BoardFileRequest{
		Action: fleetv1.BoardFileAction_BOARD_FILE_ACTION_PUT,
		Name:   u.name, Size: u.size, Project: project, Thread: thread,
	}
	buf := make([]byte, board.FilePiece)
	for {
		n := int(min(uint64(len(buf)), u.size-r.Offset))
		if _, err := io.ReadFull(u.r, buf[:n]); err != nil {
			return nil, fmt.Errorf("reading %s (did it change meanwhile?): %w", u.name, err)
		}
		r.Data = buf[:n]
		resp, err := askFile(ctx, c, r)
		if err != nil {
			return nil, err
		}
		if len(resp.GetFiles()) == 0 {
			return nil, errors.New("the board did not take the file (is its machine's fleet older?)")
		}
		f := resp.GetFiles()[0]
		if r.Offset += uint64(n); r.Offset >= u.size {
			return f, nil
		}
		r.Id = f.GetId()
	}
}

// attachments sends the files at paths to wait for a post, and returns
// their ids.
func attachments(ctx context.Context, c *client.Client, list []*upload) ([]uint32, error) {
	var ids []uint32
	for _, u := range list {
		f, err := u.send(ctx, c, "", 0)
		if err != nil {
			return nil, err
		}
		ids = append(ids, f.GetId())
	}
	return ids, nil
}

// fetch writes the file id to out, or with out "" or a folder under its
// own name there, and returns where.
func fetch(ctx context.Context, c *client.Client, w io.Writer, id uint32, out string, force bool) (string, error) {
	r := &fleetv1.BoardFileRequest{Action: fleetv1.BoardFileAction_BOARD_FILE_ACTION_GET, Id: id}
	resp, err := askFile(ctx, c, r)
	if err != nil {
		return "", err
	}
	if len(resp.GetFiles()) == 0 {
		return "", errors.New("the board did not send the file (is its machine's fleet older?)")
	}
	f := resp.GetFiles()[0]
	var tmp *os.File
	to := out
	if out != "-" {
		if st, err := os.Stat(out); out == "" || err == nil && st.IsDir() {
			// The keeper checked the name; it becomes a path here.
			if err := board.CheckFileName(f.GetName()); err != nil {
				return "", err
			}
			to = filepath.Join(out, f.GetName())
		}
		if _, err := os.Lstat(to); err == nil && !force {
			return "", fmt.Errorf("%s exists: --force overwrites it, -o names another place", to)
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if tmp, err = os.CreateTemp(filepath.Dir(to), ".fleet-*"); err != nil {
			return "", err
		}
		defer os.Remove(tmp.Name()) // gone once renamed
		defer tmp.Close()
		w = tmp
	}
	for {
		if _, err := w.Write(resp.GetData()); err != nil {
			return "", err
		}
		r.Offset += uint64(len(resp.GetData()))
		if r.Offset >= f.GetSize() {
			break
		}
		if resp, err = askFile(ctx, c, r); err != nil {
			return "", err
		}
		if len(resp.GetData()) == 0 {
			return "", fmt.Errorf("f%d ends after %d of its %d bytes", id, r.Offset, f.GetSize())
		}
	}
	if tmp == nil {
		return to, nil
	}
	if err := tmp.Chmod(0o644); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return to, os.Rename(tmp.Name(), to)
}

// fileFrom says where a file listed for the thread id belongs.
func fileFrom(f *fleetv1.BoardFile, id uint32) string {
	switch f.GetThread() {
	case 0:
		return "project " + f.GetProject()
	case id:
		return "this thread"
	}
	return "#" + strconv.Itoa(int(f.GetThread()))
}

func newBoardFilesCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "files [project|id]",
		Aliases: []string{"file"},
		Short:   "List, add and fetch files on the board",
		Long: `Files on the board are for whoever takes the work up next, on any machine:
what a task needs, and what came of it that is not in a repository they
have. A file belongs to a thread or task, or to a project for all of its
work, and is at most 100 MB. A file added with the name of one in the same
place replaces it.

Without a command: the files, of a project ("shop/" for all below it), or
those a task can use: its own, those of the tasks it needs and its
project's.`,
		Example: `  fleet board files add 12 report.pdf shots.tar.gz
  fleet board files add shop brand-kit.zip
  fleet board files 12
  fleet board files get f3 -o /tmp/in`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := &fleetv1.BoardFileRequest{Action: fleetv1.BoardFileAction_BOARD_FILE_ACTION_LIST}
			if len(args) == 1 {
				if id, ok := boardID(args[0]); ok {
					r.Thread = id
				} else {
					r.Project = args[0]
				}
			}
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				resp, err := askFile(ctx, c, r)
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				if asJSON {
					return writeProtoJSON(out, resp.GetFiles())
				}
				if len(resp.GetFiles()) == 0 {
					fmt.Fprintln(out, "no files (add one with: fleet board files add <project|id> <path>)")
					return nil
				}
				t := newTable(out, "FILE", "NAME", "SIZE", "IN", "BY", "ADDED")
				for _, f := range resp.GetFiles() {
					in := f.GetProject()
					if f.GetThread() != 0 {
						in += " #" + strconv.Itoa(int(f.GetThread()))
					}
					t.row("f"+strconv.Itoa(int(f.GetId())), f.GetName(), board.FileSize(f.GetSize()), in, board.ActorName(f.GetAuthor()), age(f.GetCreatedAtMs()))
				}
				t.flush()
				if resp.GetMore() {
					fmt.Fprintln(cmd.ErrOrStderr(), "there are older ones: name a project or a task")
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	var name string
	add := &cobra.Command{
		Use:   "add <project|id> <path...>",
		Short: "Put files on the board, for a task or a project",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var project string
			id, isThread := boardID(args[0])
			if !isThread {
				project = args[0]
			}
			list, err := openUploads(cmd, args[1:], name)
			if err != nil {
				return err
			}
			defer closeUploads(list)
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				for _, u := range list {
					f, err := u.send(ctx, c, project, id)
					if err != nil {
						return err
					}
					in := f.GetProject()
					if f.GetThread() != 0 {
						in = "#" + strconv.Itoa(int(f.GetThread()))
					}
					fmt.Fprintf(cmd.OutOrStdout(), "f%d %s (%s) added to %s\n", f.GetId(), f.GetName(), board.FileSize(f.GetSize()), in)
				}
				return nil
			})
		},
	}
	add.Flags().StringVar(&name, "name", "", "the name on the board (with one file; needed for \"-\", which reads stdin)")

	var (
		out   string
		force bool
	)
	get := &cobra.Command{
		Use:   "get <file...>",
		Short: "Fetch files from the board, into this folder",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ids := make([]uint32, len(args))
			for i, a := range args {
				var err error
				if ids[i], err = fileID(a); err != nil {
					return err
				}
			}
			if st, err := os.Stat(out); len(ids) > 1 && out != "" && (err != nil || !st.IsDir()) {
				return errors.New("-o names a folder that exists when there are several files")
			}
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				for _, id := range ids {
					to, err := fetch(ctx, c, cmd.OutOrStdout(), id, out, force)
					if err != nil {
						return err
					}
					if out != "-" {
						if abs, err := filepath.Abs(to); err == nil {
							to = abs
						}
						fmt.Fprintln(cmd.OutOrStdout(), to)
					}
				}
				return nil
			})
		},
	}
	get.Flags().StringVarP(&out, "output", "o", "", "the folder or file to write to, \"-\" for stdout")
	get.Flags().BoolVarP(&force, "force", "f", false, "overwrite what is there")

	rm := &cobra.Command{
		Use:     "rm <file...>",
		Aliases: []string{"remove"},
		Short:   "Remove files you added from the board",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, c *client.Client) error {
				for _, a := range args {
					id, err := fileID(a)
					if err != nil {
						return err
					}
					resp, err := askFile(ctx, c, &fleetv1.BoardFileRequest{Action: fleetv1.BoardFileAction_BOARD_FILE_ACTION_REMOVE, Id: id})
					if err != nil {
						return err
					}
					for _, f := range resp.GetFiles() {
						fmt.Fprintf(cmd.OutOrStdout(), "removed f%d %s\n", f.GetId(), f.GetName())
					}
				}
				return nil
			})
		},
	}
	cmd.AddCommand(add, get, rm)
	return cmd
}
