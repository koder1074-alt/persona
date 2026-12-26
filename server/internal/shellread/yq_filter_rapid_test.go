package shellread

import (
	"fmt"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func genSafeYqField(t *rapid.T) string {
	return rapid.SampledFrom([]string{".name", ".metadata.name", ".spec.replicas", ".items[0]", ".a", ".b"}).Draw(t, "field")
}

func genSafeYqLiteralWithEq(t *rapid.T) string {
	k := rapid.StringMatching(`[a-z]{1,6}`).Draw(t, "key")
	v := rapid.StringMatching(`[a-z0-9]{1,6}`).Draw(t, "val")
	return fmt.Sprintf("%s=%s", k, v)
}

func TestYqFilterRapidProperties(t *testing.T) {
	t.Run("safe wrapped projections accepted", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			field := genSafeYqField(t)
			lit := genSafeYqLiteralWithEq(t)
			lead := rapid.SampledFrom([]string{"", " ", "\t", "  "}).Draw(t, "lead")
			trail := rapid.SampledFrom([]string{"", " ", "\n"}).Draw(t, "trail")
			kind := rapid.IntRange(0, 4).Draw(t, "kind")

			var core string
			switch kind {
			case 0:
				core = fmt.Sprintf("[%s, %q]", field, lit)
			case 1:
				core = fmt.Sprintf("{v: %s, tag: %q}", field, lit)
			case 2:
				core = fmt.Sprintf("(%s // %q)", field, lit)
			case 3:
				core = fmt.Sprintf(`["\(%s // %q)"]`, field, lit)
			default:
				core = fmt.Sprintf(`(%s == %q)`, field, lit)
			}
			expr := lead + core + trail
			if !YqQuery([]string{"yq", "-r", expr}) {
				t.Fatalf("YqQuery rejected safe projection %q", expr)
			}
			if !YqReads([]string{"-r", expr, "config.yaml"}) {
				t.Fatalf("YqReads rejected safe projection %q", expr)
			}
		})
	})

	t.Run("assignments rejected even inside projections and interpolations", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			field := genSafeYqField(t)
			op := rapid.SampledFrom([]string{"=", "|=", "+=", "-=", "*=", "/=", "%=", "//="}).Draw(t, "op")
			rhs := rapid.SampledFrom([]string{"1", `"x"`, ".other"}).Draw(t, "rhs")
			assign := fmt.Sprintf("%s %s %s", field, op, rhs)
			wrapper := rapid.IntRange(0, 3).Draw(t, "wrapper")

			var expr string
			switch wrapper {
			case 0:
				expr = "[" + assign + "]"
			case 1:
				expr = "{v: (" + assign + ")}"
			case 2:
				expr = "(" + assign + ")"
			default:
				expr = fmt.Sprintf(`["\(%s)"]`, assign)
			}
			if isSafeYqFilterExpr(expr) {
				t.Fatalf("isSafeYqFilterExpr accepted assignment %q", expr)
			}
			if YqQuery([]string{"yq", expr}) {
				t.Fatalf("YqQuery accepted assignment %q", expr)
			}
		})
	})

	t.Run("bare paths and guarded dotfiles rejected", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			lead := rapid.SampledFrom([]string{"", " ", "\t"}).Draw(t, "lead")
			trail := rapid.SampledFrom([]string{"", " ", "\n"}).Draw(t, "trail")
			kind := rapid.IntRange(0, 2).Draw(t, "kind")

			var raw string
			switch kind {
			case 0:
				stem := rapid.StringMatching(`[a-z][a-z0-9_-]{0,8}`).Draw(t, "stem")
				ext := rapid.SampledFrom([]string{"", ".yaml", ".yml", ".json", ".toml"}).Draw(t, "ext")
				raw = stem + ext
			case 1:
				seg := rapid.StringMatching(`[a-z]{1,8}`).Draw(t, "seg")
				raw = "/" + seg + "/secret"
			default:
				dot := rapid.SampledFrom([]string{".env", ".env.local", ".env.prod", ".pypirc", ".netrc", ".claude.json", ".ssh"}).Draw(t, "dot")
				if rapid.Bool().Draw(t, "upper") {
					dot = strings.ToUpper(dot)
				}
				raw = dot
			}
			expr := lead + raw + trail
			if YqQuery([]string{"yq", expr}) {
				t.Fatalf("YqQuery accepted path/dotfile %q", expr)
			}
		})
	})
}
