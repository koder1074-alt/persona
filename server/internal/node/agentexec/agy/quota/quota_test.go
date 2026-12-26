package quota

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestMinutes(t *testing.T) {
	for window, want := range map[string]int{"daily": 1440, "30m": 30, "1w": 10080, "7d": 10080, "1.5h": 90, "90s": 0, "5 h": 0, "99999999999999999999h": 0} {
		if got := minutes(window, ""); got != want {
			t.Errorf("%q = %d minutes, want %d", window, got, want)
		}
	}
	for id, want := range map[string]int{"gemini-5h": 300, "five_hour": 300, "3p-weekly": 10080, "x-7d": 10080, "other": 0} {
		if got := minutes("", id); got != want {
			t.Errorf("bucket %q = %d minutes, want %d", id, got, want)
		}
	}
}

// usageObjects are the candidates that decode as an object naming the usage command.
func usageObjects(out string) []string {
	var found []string
	for c := range candidates([]byte(out)) {
		var v struct{ Command *struct{ Name string } }
		if json.Unmarshal(c, &v) == nil && v.Command != nil && v.Command.Name == "usage" {
			found = append(found, string(c))
		}
	}
	return found
}

func TestCandidates(t *testing.T) {
	usage := `{"command":{"name":"usage","data":{"buckets":[]}}}`
	// A trailing status line of agy's own is a candidate of its own; the usage line before it is still found.
	if got := usageObjects(usage + "\n" + `{"status":"ERROR","event":"telemetry"}` + "\n"); !slices.Equal(got, []string{usage}) {
		t.Fatalf("trailing line: %q", got)
	}
	// Shell startup output before pretty-printed multi-line JSON, and output after it on its own line.
	pretty := "{\n  \"status\": \"SUCCESS\",\n  \"command\": {\n    \"name\": \"usage\",\n    \"data\": {\"buckets\": []}\n  }\n}"
	if got := usageObjects("welcome to zsh\n" + pretty + "\ngoodbye\n"); len(got) != 1 {
		t.Fatalf("banner: %q", got)
	}
	// Output on the same line as the closing brace rejects that object.
	if got := usageObjects("welcome to zsh\n" + pretty + "garbage\n"); len(got) != 0 {
		t.Fatalf("trailing garbage: %q", got)
	}
	if got := usageObjects("  \n"); len(got) != 0 {
		t.Fatalf("empty: %q", got)
	}
	// Indented multi-line JSON preceded by shell startup output is decoded.
	indented := "  {\n    \"status\": \"SUCCESS\",\n    \"command\": {\n      \"name\": \"usage\",\n      \"data\": {\"buckets\": []}\n    }\n  }"
	if got := usageObjects("welcome to zsh\n" + indented + "\ngoodbye\n"); len(got) != 1 {
		t.Fatalf("indented multi-line: %q", got)
	}
	// Multi-line JSON whose opening line ends with '}' (not itself complete JSON) is still decoded.
	braceEndOpen := "{\"meta\": {}\n  ,\"status\": \"SUCCESS\",\n  \"command\": {\"name\": \"usage\", \"data\": {\"buckets\": []}}\n}"
	if got := usageObjects("welcome to zsh\n" + braceEndOpen + "\n"); len(got) != 1 {
		t.Fatalf("brace-ending first line: %q", got)
	}
}
