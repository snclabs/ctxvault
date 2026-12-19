package yamlite

import (
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	doc := `
# a comment
version: 1
mode: standard          # trailing comment
server:
  bind: 0.0.0.0
  port: 7410
  note: "a # inside quotes: stays"
  empty:
flags: [a, "b, c", 3, true]
none: {}
items:
  - id: one
    aliases: [x, y]
  - id: two
    text: |
      first line
        indented # not a comment
      last line
  - plain
url: http://host:8080/v1
ratio: 0.82
quoted: 'it''s'
`
	got, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"version": int64(1), "mode": "standard",
		"server": map[string]any{"bind": "0.0.0.0", "port": int64(7410), "note": "a # inside quotes: stays", "empty": nil},
		"flags":  []any{"a", "b, c", int64(3), true},
		"none":   map[string]any{},
		"items": []any{
			map[string]any{"id": "one", "aliases": []any{"x", "y"}},
			map[string]any{"id": "two", "text": "first line\n  indented # not a comment\nlast line\n"},
			"plain",
		},
		"url": "http://host:8080/v1", "ratio": 0.82, "quoted": "it's",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %#v\nwant %#v", got, want)
	}
}

func TestParseRejectsWhatItDoesNotSupport(t *testing.T) {
	cases := map[string]string{
		"duplicate key":   "a: 1\na: 2\n",
		"anchor":          "a: &x 1\n",
		"alias":           "a: *x\n",
		"bad indentation": "a:\n  b: 1\n c: 2\n",
		"open flow list":  "a: [1, 2\n",
		"stray text":      "just some words\n",
	}
	for name, doc := range cases {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted %q", name, doc)
		} else if !strings.HasPrefix(err.Error(), "line ") {
			t.Errorf("%s: the error does not name a line: %v", name, err)
		}
	}
}

func TestEmptyDocument(t *testing.T) {
	got, err := Parse([]byte("# nothing here\n\n"))
	if err != nil || len(got.(map[string]any)) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}

func TestOnlyOneDocument(t *testing.T) {
	if _, err := Parse([]byte("---\na: 1\n")); err != nil {
		t.Errorf("a leading document marker was refused: %v", err)
	}
	if _, err := Parse([]byte("a: 1\n---\nb: 2\n")); err == nil {
		t.Error("a second document was accepted")
	}
}
