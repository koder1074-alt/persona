package codexhooks

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestEditSettingsSkipsIdenticalSerialization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	original := []byte("{\n  \"hooks\": {\n    \"SessionStart\": []\n  }\n}\n")
	if err := os.WriteFile(path, original, 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := EditSettings(path, true, func(top *JSONObject) (bool, error) {
		// Simulate a callback that marks its work done even though the ordered
		// document and every raw JSON value are unchanged.
		return true, nil
	})
	if err != nil || changed {
		t.Fatalf("EditSettings = %v, %v; want false, nil", changed, err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !before.ModTime().Equal(after.ModTime()) || !os.SameFile(before, after) {
		t.Fatalf("identical output replaced the file: before=%v after=%v same_file=%v",
			before.ModTime(), after.ModTime(), os.SameFile(before, after))
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, original) {
		t.Fatal("original bytes changed")
	}
	backups, err := filepath.Glob(path + ".persona-bak-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 0 {
		t.Fatalf("backups created for identical output: %v", backups)
	}
}

func TestJSONObjectDuplicateKeysLastWinsAndNoShadowing(t *testing.T) {
	t.Parallel()

	raw := []byte(`{"hooks": {}, "theme": "dark", "hooks": {"Stop": [{"hooks": []}]}}`)
	var obj JSONObject
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(obj) != 2 {
		t.Fatalf("expected 2 deduplicated members, got %d: %+v", len(obj), obj)
	}
	got, ok := obj.Get("hooks")
	if !ok || !bytes.Contains(got, []byte(`"Stop"`)) {
		t.Fatalf("Get(hooks) = %s (ok=%v), want last value containing Stop", string(got), ok)
	}

	obj.Set("hooks", json.RawMessage(`{"SessionStart":[]}`))
	out, err := MarshalPlain(obj)
	if err != nil {
		t.Fatalf("MarshalPlain: %v", err)
	}
	if count := bytes.Count(out, []byte(`"hooks"`)); count != 1 {
		t.Fatalf("expected single hooks key after Set, got %d in %s", count, string(out))
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("output invalid JSON: %v", err)
	}
	if !bytes.Contains(decoded["hooks"], []byte(`"SessionStart"`)) {
		t.Fatalf("decoded hooks = %s, want SessionStart", string(decoded["hooks"]))
	}

	// Manually constructed duplicate members must also resolve last-wins in Get and collapse in Set.
	manual := JSONObject{
		{Key: "a", Val: json.RawMessage(`1`)},
		{Key: "b", Val: json.RawMessage(`2`)},
		{Key: "a", Val: json.RawMessage(`3`)},
	}
	if v, ok := manual.Get("a"); !ok || string(v) != "3" {
		t.Fatalf("manual Get(a) = %s (ok=%v), want 3", string(v), ok)
	}
	manual.Set("a", 4)
	if len(manual) != 2 {
		t.Fatalf("manual Set left duplicate entries: %+v", manual)
	}
	if v, ok := manual.Get("a"); !ok || string(v) != "4" {
		t.Fatalf("manual Get(a) after Set = %s (ok=%v), want 4", string(v), ok)
	}
}

func TestJSONObjectDirectUnmarshalRejectsMalformedAndTrailing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		in   string
	}{
		{"unclosed empty object", `{`},
		{"unclosed object", `{"a":1`},
		{"trailing token", `{"a":1} {"b":2}`},
		{"trailing garbage", `{"a":1} garbage`},
		{"not an object", `[1,2]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var obj JSONObject
			if err := obj.UnmarshalJSON([]byte(tc.in)); err == nil {
				t.Fatalf("UnmarshalJSON(%q) succeeded, want error", tc.in)
			}
		})
	}
}

func TestIndentOfCRLFBlankLines(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"indented blank CRLF line before 4-space member", "{\r\n  \r\n    \"hooks\": {}\r\n}\r\n", "    "},
		{"indented blank CRLF line before tab member", "{\r\n  \r\n\t\"hooks\": {}\r\n}\r\n", "\t"},
		{"LF blank line before 4-space member", "{\n  \n    \"hooks\": {}\n}\n", "    "},
		{"single-line compact object defaults to two spaces", `{"hooks":{}}`, "  "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IndentOf([]byte(tc.in)); got != tc.want {
				t.Fatalf("IndentOf(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRapidJSONObjectMatchesMapSemantics(t *testing.T) {
	t.Parallel()

	keys := []string{"hooks", "theme", "model", "extra"}
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 8).Draw(rt, "n")
		var buf bytes.Buffer
		buf.WriteByte('{')
		want := map[string]int{}
		for i := 0; i < n; i++ {
			if i > 0 {
				buf.WriteByte(',')
			}
			k := rapid.SampledFrom(keys).Draw(rt, "k")
			v := rapid.IntRange(0, 100).Draw(rt, "v")
			want[k] = v
			kb, _ := json.Marshal(k)
			vb, _ := json.Marshal(v)
			buf.Write(kb)
			buf.WriteByte(':')
			buf.Write(vb)
		}
		buf.WriteByte('}')

		var obj JSONObject
		if err := json.Unmarshal(buf.Bytes(), &obj); err != nil {
			rt.Fatalf("Unmarshal(%s): %v", buf.String(), err)
		}
		if len(obj) != len(want) {
			rt.Fatalf("len(obj)=%d, want %d for %s", len(obj), len(want), buf.String())
		}
		for k, wv := range want {
			raw, ok := obj.Get(k)
			if !ok {
				rt.Fatalf("missing key %q in %+v", k, obj)
			}
			var got int
			if err := json.Unmarshal(raw, &got); err != nil || got != wv {
				rt.Fatalf("Get(%q)=%s, want %d", k, string(raw), wv)
			}
		}
		// Updating a key must produce a single occurrence matching map semantics.
		setKey := rapid.SampledFrom(keys).Draw(rt, "setKey")
		setVal := rapid.IntRange(101, 200).Draw(rt, "setVal")
		obj.Set(setKey, setVal)
		want[setKey] = setVal
		out, err := MarshalPlain(obj)
		if err != nil {
			rt.Fatalf("MarshalPlain: %v", err)
		}
		if strings.Count(string(out), `"`+setKey+`":`) != 1 {
			rt.Fatalf("expected 1 occurrence of %q in %s", setKey, string(out))
		}
		var roundTrip map[string]int
		if err := json.Unmarshal(out, &roundTrip); err != nil {
			rt.Fatalf("round-trip unmarshal: %v", err)
		}
		if len(roundTrip) != len(want) {
			rt.Fatalf("roundTrip len=%d, want %d", len(roundTrip), len(want))
		}
		for k, wv := range want {
			if roundTrip[k] != wv {
				rt.Fatalf("roundTrip[%q]=%d, want %d", k, roundTrip[k], wv)
			}
		}
	})
}
