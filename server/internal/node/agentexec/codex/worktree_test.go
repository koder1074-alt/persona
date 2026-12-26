package codex_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/node/agentexec/codex"
	"github.com/nwverse/persona/server/internal/node/agentexec/codex/codexstart"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/taskworkspace"
)

func TestWorktreeArgs(t *testing.T) {
	cwd := t.TempDir()
	git := filepath.Join(t.TempDir(), ".git")
	repos := []taskworkspace.Instance{{CommonDir: git}}
	flags := map[string]bool{"-s": true, "--sandbox": true, "--model": true, "--add-dir": true, "-a": true, "-c": true, "-p": true, "--profile": true}
	for _, tc := range []struct {
		name, mode string
		args       []string
		add        bool
	}{
		{"default", proto.ModeDefault, nil, false},
		{"inherit", "", nil, false},
		{"approval only", proto.ModeDefault, []string{"-a", "never"}, false},
		{"read only", proto.ModeDefault, []string{"-s", "read-only"}, false},
		{"plan wins", proto.ModePlan, []string{"--sandbox=workspace-write"}, false},
		{"readonly wins", "readonly", []string{"--yolo"}, false},
		{"workspace", proto.ModeDefault, []string{"-s", "workspace-write", "-a", "on-request"}, true},
		{"full access", "", []string{"--sandbox=danger-full-access"}, true},
		{"bypass", proto.ModeBypass, nil, true},
		{"automatic review", "", []string{"--approve-for-me"}, true},
		{"legacy full auto", "", []string{"--full-auto"}, true},
		{"explicit read only wins", proto.ModeBypass, []string{"--sandbox=read-only"}, false},
		{"local alias", "", []string{"--yolo"}, true},
		{"profile", "", []string{"-P", "restricted", "--sandbox=workspace-write"}, false},
		{"config profile", "", []string{"--profile", "restricted", "--sandbox=workspace-write"}, false},
		{"config override", "", []string{"--sandbox=workspace-write", "-c", `default_permissions="restricted"`}, false},
		{"existing root", "", []string{"--sandbox=workspace-write", "--add-dir", git}, true},
		{"remote", proto.ModeBypass, []string{"--remote=ws://example.invalid"}, false},
		{"manual root", proto.ModeDefault, []string{"--add-dir", git}, false},
		{"value", proto.ModeDefault, []string{"--model", "--yolo"}, false},
		{"prompt", proto.ModeDefault, []string{"--", "--sandbox=workspace-write"}, false},
		{"unknown", "", []string{"--sandbox=custom"}, false},
		{"incomplete", "", []string{"--sandbox=workspace-write", "-c"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argv := append([]string{"codex"}, tc.args...)
			want := slices.Clone(argv)
			if tc.add {
				if tc.name == "existing root" {
					want = slices.Clone(argv)
				} else {
					want = append(want, "--add-dir", git)
				}
			}
			got := codex.WorktreeArgs(argv, tc.mode, repos, flags)
			if !slices.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
			if plain := codex.WorktreeArgs(argv, tc.mode, nil, flags); !slices.Equal(plain, argv) {
				t.Fatalf("non-worktree changed: %q", plain)
			}
			if tc.name == "default" || tc.name == "workspace" {
				plan := codexstart.PlanArgs(got, cwd, codexstart.Execution{}, codexstart.Ports{})
				var roots []string
				if tc.add {
					roots = []string{cwd, git}
				}
				if !plan.OK() || !slices.Equal(plan.WorkspaceRoots(), roots) {
					t.Fatalf("thread roots %q, want %q", plan.WorkspaceRoots(), roots)
				}
			}
		})
	}
}

func TestWorktreeArgsSkipEmptyAndDuplicateRoots(t *testing.T) {
	argv := []string{"codex", "--sandbox=workspace-write", "--add-dir", "one.git"}
	repos := []taskworkspace.Instance{{CommonDir: ""}, {CommonDir: "one.git"}, {CommonDir: "two.git"}, {CommonDir: "two.git"}}
	want := []string{"codex", "--sandbox=workspace-write", "--add-dir", "one.git", "--add-dir", "two.git"}
	if got := codex.WorktreeArgs(argv, proto.ModeDefault, repos, nil); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := codex.WorktreeArgs(argv, proto.ModeDefault, repos[:2], nil); !slices.Equal(got, argv) {
		t.Fatalf("empty or duplicate roots changed argv: %q", got)
	}
}

func TestWorktreeRootsPrecedePrompt(t *testing.T) {
	argv := []string{"codex", "--sandbox=workspace-write", "--", "--sandbox=read-only"}
	repos := []taskworkspace.Instance{{CommonDir: "one.git"}, {CommonDir: "two.git"}}
	want := []string{"codex", "--sandbox=workspace-write", "--add-dir", "one.git", "--add-dir", "two.git", "--", "--sandbox=read-only"}
	if got := codex.WorktreeArgs(argv, proto.ModeDefault, repos, nil); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
