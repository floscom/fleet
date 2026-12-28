package board

import (
	"bytes"
	"context"
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
)

func TestFiles(t *testing.T) {
	s, err := Open(t.TempDir() + "/board.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	flo := &fleetv1.BoardActor{MachineId: "m", Name: "flo"}
	ag := &fleetv1.BoardActor{MachineId: "m", AgentId: "a1", Name: "claude-1"}

	do := func(a *fleetv1.BoardActor, req *fleetv1.BoardRequest) (*fleetv1.BoardResponse, error) {
		req.Actor = a
		return s.Do(context.Background(), req)
	}
	op := func(a *fleetv1.BoardActor, f *fleetv1.BoardFileRequest) (*fleetv1.BoardResponse, error) {
		return do(a, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_File{File: f}})
	}
	// put sends data in two pieces, the first of them twice.
	put := func(a *fleetv1.BoardActor, project string, thread uint32, name string, data []byte) uint32 {
		t.Helper()
		half := len(data) / 2
		r := &fleetv1.BoardFileRequest{Action: fleetv1.BoardFileAction_BOARD_FILE_ACTION_PUT, Project: project, Thread: thread, Name: name, Size: uint64(len(data)), Data: data[:half]}
		resp, err := op(a, r)
		if err != nil {
			t.Fatal(err)
		}
		r.Id = resp.Files[0].Id
		if _, err := op(a, r); err != nil {
			t.Fatalf("a piece sent again: %v", err)
		}
		r.Offset, r.Data = uint64(half), data[half:]
		if _, err := op(a, r); err != nil {
			t.Fatal(err)
		}
		return r.Id
	}
	post := func(r *fleetv1.PostBoardRequest) uint32 {
		t.Helper()
		resp, err := do(flo, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Post{Post: r}})
		if err != nil {
			t.Fatal(err)
		}
		return resp.Threads[0].Id
	}
	names := func(thread uint32) string {
		t.Helper()
		resp, err := do(ag, &fleetv1.BoardRequest{Op: &fleetv1.BoardRequest_Read{Read: &fleetv1.ReadBoardThreadRequest{Id: thread}}})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, f := range resp.Threads[0].Files {
			out = append(out, f.Name)
		}
		return strings.Join(out, " ")
	}

	staged := put(flo, "", 0, "brief.md", []byte("do it"))
	first := post(&fleetv1.PostBoardRequest{Project: "shop", Text: "first", Task: &fleetv1.BoardTaskSpec{}, Files: []uint32{staged}})
	next := post(&fleetv1.PostBoardRequest{Project: "shop", Text: "next", Task: &fleetv1.BoardTaskSpec{Needs: []string{"1"}}})
	put(ag, "shop", 0, "brand.zip", []byte("zip"))
	old := put(ag, "", first, "out.txt", []byte("one"))
	data := bytes.Repeat([]byte("x"), 1001)
	id := put(ag, "", first, "out.txt", data)

	if got := names(first); got != "brief.md out.txt brand.zip" {
		t.Errorf("files of the task: %q", got)
	}
	if got := names(next); got != "brief.md out.txt brand.zip" {
		t.Errorf("files of the task that needs it: %q", got)
	}
	get := func(id uint32) ([]byte, error) {
		var out []byte
		for {
			r, err := op(flo, &fleetv1.BoardFileRequest{Action: fleetv1.BoardFileAction_BOARD_FILE_ACTION_GET, Id: id, Offset: uint64(len(out))})
			if err != nil {
				return nil, err
			}
			out = append(out, r.Data...)
			if uint64(len(out)) >= r.Files[0].Size {
				return out, nil
			}
		}
	}
	if got, err := get(id); err != nil || !bytes.Equal(got, data) {
		t.Errorf("get: %d bytes, %v", len(got), err)
	}
	if _, err := get(old); err == nil {
		t.Error("the replaced file is still there")
	}

	rm := &fleetv1.BoardFileRequest{Action: fleetv1.BoardFileAction_BOARD_FILE_ACTION_REMOVE, Id: staged}
	if _, err := op(ag, rm); err == nil {
		t.Error("an agent removed a person's file")
	}
	if _, err := op(flo, rm); err != nil {
		t.Error(err)
	}
	for _, name := range []string{"", "..", "a/b", "a\nb"} {
		if _, err := op(ag, &fleetv1.BoardFileRequest{Action: fleetv1.BoardFileAction_BOARD_FILE_ACTION_PUT, Name: name}); err == nil {
			t.Errorf("took the name %q", name)
		}
	}
}
