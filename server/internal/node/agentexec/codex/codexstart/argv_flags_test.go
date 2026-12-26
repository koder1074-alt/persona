package codexstart

import (
	"slices"
	"testing"

	"pgregory.net/rapid"
)

func TestOwnProcessTerminatorAndAttachedShortFlags(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"attached -c config flag", []string{"codex", "-cmodel=o3"}, "-c"},
		{"attached -c with equals", []string{"codex", "-c=model=o3"}, "-c"},
		{"attached -p profile flag", []string{"codex", "-pprod"}, "-p"},
		{"attached -p with equals", []string{"codex", "-p=prod"}, "-p"},
		{"uppercase -C cd flag is not -c", []string{"codex", "-C/tmp/work"}, ""},
		{"config flag after -- terminator ignored", []string{"codex", "--", "-c", "model=o3"}, ""},
		{"attached short flag after -- terminator ignored", []string{"codex", "--", "-pprod"}, ""},
		{"long config flag after -- terminator ignored", []string{"codex", "--", "--profile=prod"}, ""},
		{"remote before -- still wins over config flag", []string{"codex", "-cmodel=o3", "--remote=ws://host"}, ""},
		{"remote after -- does not mask own-process flag before --", []string{"codex", "-cmodel=o3", "--", "--remote=ws://host"}, "-c"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := OwnProcess(tc.argv); got != tc.want {
				t.Fatalf("OwnProcess(%q) = %q, want %q", tc.argv, got, tc.want)
			}
		})
	}
}

func TestWithoutDefaultModelAllSpellings(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		argv []string
		want []string
	}{
		{"--model=default", []string{"codex", "--model=default", "--yolo"}, []string{"codex", "--yolo"}},
		{"--model default", []string{"codex", "--model", "default", "--yolo"}, []string{"codex", "--yolo"}},
		{"-m default", []string{"codex", "-m", "default", "--yolo"}, []string{"codex", "--yolo"}},
		{"-m=default", []string{"codex", "-m=default", "--yolo"}, []string{"codex", "--yolo"}},
		{"-mdefault", []string{"codex", "-mdefault", "--yolo"}, []string{"codex", "--yolo"}},
		{"real model prefixed with default preserved", []string{"codex", "-mdefault-v2", "-m=default-v3"}, []string{"codex", "-mdefault-v2", "-m=default-v3"}},
		{"default placeholder after -- preserved", []string{"codex", "-mdefault", "--", "-m=default", "-mdefault", "--model", "default"}, []string{"codex", "--", "-m=default", "-mdefault", "--model", "default"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WithoutDefaultModel(tc.argv); !slices.Equal(got, tc.want) {
				t.Fatalf("WithoutDefaultModel(%q) = %q, want %q", tc.argv, got, tc.want)
			}
		})
	}
}

func TestRapidOwnProcessAndWithoutDefaultModel(t *testing.T) {
	t.Parallel()

	t.Run("flags after -- never trigger OwnProcess", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			flag := rapid.SampledFrom(ConfigFlags).Draw(rt, "flag")
			val := rapid.StringMatching(`[a-z0-9_=-]{1,10}`).Draw(rt, "val")
			trailing := []string{"--", flag, val, flag + val, flag + "=" + val}
			argv := append([]string{"codex", "--model", "gpt-5"}, trailing...)
			if got := OwnProcess(argv); got != "" {
				rt.Fatalf("OwnProcess(%q) = %q, want empty", argv, got)
			}
		})
	})

	t.Run("attached short config flags always detected before --", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			short := rapid.SampledFrom([]string{"-c", "-p"}).Draw(rt, "short")
			val := rapid.StringMatching(`[a-z][a-z0-9_=-]{0,10}`).Draw(rt, "val")
			sep := rapid.SampledFrom([]string{"", "="}).Draw(rt, "sep")
			argv := []string{"codex", short + sep + val}
			if got := OwnProcess(argv); got != short {
				rt.Fatalf("OwnProcess(%q) = %q, want %q", argv, got, short)
			}
		})
	})

	t.Run("WithoutDefaultModel strips all placeholder spellings before -- and preserves suffix", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			spellings := [][]string{
				{"--model=default"},
				{"--model", "default"},
				{"-m", "default"},
				{"-m=default"},
				{"-mdefault"},
			}
			chosen := rapid.SampledFrom(spellings).Draw(rt, "spelling")
			suffix := rapid.SampledFrom(spellings).Draw(rt, "suffix")
			argv := append([]string{"codex"}, chosen...)
			argv = append(argv, "--")
			argv = append(argv, suffix...)
			want := append([]string{"codex", "--"}, suffix...)
			if got := WithoutDefaultModel(argv); !slices.Equal(got, want) {
				rt.Fatalf("WithoutDefaultModel(%q) = %q, want %q", argv, got, want)
			}
		})
	})
}
