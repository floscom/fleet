package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	fleetv1 "fleet/gen/fleetv1"
)

func TestReadPlan(t *testing.T) {
	plan, err := readPlan([]byte(`[
	  {"key": "api", "text": "Add the endpoint", "for": "zerox:api"},
	  {"key": "site", "text": "Use it", "needs": ["api", 12, "13"], "for": "/srv/site", "agent": "codex", "model": "m", "effort": "high"},
	  {"text": "Tell people", "needs": "site", "no_start": true}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 3 || plan[0].GetKey() != "api" || plan[0].GetAssign() != "zerox:api" {
		t.Fatalf("plan: %v", plan)
	}
	site := plan[1]
	if !slices.Equal(site.GetNeeds(), []string{"api", "12", "13"}) || site.GetAssign() != ":/srv/site" ||
		site.GetStart().GetAdapter() != "codex" || site.GetStart().GetModel() != "m" || site.GetStart().GetEffort() != "high" {
		t.Errorf("site: %v", site)
	}
	if !slices.Equal(plan[2].GetNeeds(), []string{"site"}) || !plan[2].GetStart().GetHold() {
		t.Errorf("one need, held: %v", plan[2])
	}
	for body, want := range map[string]string{
		`{"text": "x"}`:                   "no JSON list of tasks",
		`[]`:                              "has no tasks",
		`[{"text": "x", "assignee": ""}]`: "assignee",
	} {
		if _, err := readPlan([]byte(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestBoardTarget(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	for ref, want := range map[string]string{
		"":              "",
		"s3:api":        "s3:api",
		"claude-api-1":  "claude-api-1",
		"claude-1@s3":   "claude-1@s3",
		".":             ":" + wd,
		"./x":           ":" + filepath.Join(wd, "x"),
		"~/code":        ":" + filepath.Join(home, "code"),
		"/srv/api":      ":/srv/api",
		"s3:/srv/api":   "s3:/srv/api",
		":api/sub/path": ":api/sub/path",
	} {
		if got, err := boardTarget(ref); err != nil || got != want {
			t.Errorf("boardTarget(%q) = %q, %v; want %q", ref, got, err, want)
		}
	}
}

func TestTaskStates(t *testing.T) {
	if got, err := taskStates([]string{"open", "failed"}); err != nil || len(got) != 5 {
		t.Errorf("open and failed: %v, %v", got, err)
	}
	if got, err := taskStates([]string{"all"}); err != nil || got != nil {
		t.Errorf("all: %v, %v", got, err)
	}
	if _, err := taskStates([]string{"done"}); err == nil {
		t.Error("an unknown state was taken")
	}
	th := &fleetv1.BoardThread{Id: 12, Text: "# Add it\n\nmore", Task: &fleetv1.BoardTask{
		State: fleetv1.BoardTaskState_BOARD_TASK_STATE_WAITING, OpenNeeds: []uint32{3, 4}, Start: &fleetv1.BoardStart{},
		Assignee: &fleetv1.BoardTarget{Machine: "s3", Root: "api"},
	}}
	if got := taskLine(th); got != "#12 waiting for #3 #4 for s3:api, fleet starts an agent for it once it is ready: Add it" {
		t.Errorf("line: %q", got)
	}
}
