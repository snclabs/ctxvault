package naming

import (
	"strings"
	"testing"
)

func TestNamesFollowEachDatabase(t *testing.T) {
	l, err := For("oracle", "", "ctxvault", "", false)
	if err != nil || l.Contexts != "CTXVAULT_CONTEXTS" || l.Meta != "CTXVAULT_META" {
		t.Fatalf("oracle: %+v %v", l, err)
	}
	l, _ = For("postgres", "", "My-App", "billing", true)
	if l.Contexts != "my_app_billing_contexts" || l.Meta != "my_app_meta" {
		t.Fatalf("postgres per namespace: %+v", l)
	}
	l, _ = For("redis", "{prefix}:{object}", "cv", "", false)
	if l.Chunks != "cv:chunks" {
		t.Fatalf("redis keeps ':': %+v", l)
	}
	l, _ = For("elasticsearch", "", "CV", "", false)
	if l.Contexts != "cv_contexts" {
		t.Fatalf("search indexes are lower case: %+v", l)
	}
	if n, _ := Name("postgres", "", "9lives", "", "meta"); !strings.HasPrefix(n, "t_9lives") {
		t.Fatalf("a leading digit must get a letter in front: %s", n)
	}
}

// Long names are shortened to the database limit and stay distinct.
func TestLongNamesStayUnique(t *testing.T) {
	ns1 := strings.Repeat("a", 31) + "1"
	ns2 := strings.Repeat("a", 31) + "2"
	a, _ := Name("oracle", PerNamespaceTemplate, "ctxvault", ns1, Contexts)
	b, _ := Name("oracle", PerNamespaceTemplate, "ctxvault", ns2, Contexts)
	if len(a) > 30 || len(b) > 30 || a == b {
		t.Fatalf("oracle names %q and %q", a, b)
	}
	c, _ := Name("cassandra", PerNamespaceTemplate, "ctxvault", ns1, Contexts)
	if len(c) > 48 {
		t.Fatalf("cassandra name too long: %q", c)
	}
}

func TestTemplateChecks(t *testing.T) {
	if _, err := Name("mysql", "{prefix}_{table}", "x", "", "meta"); err == nil {
		t.Fatal("unknown placeholder accepted")
	}
	if _, err := For("mysql", "{prefix}_{object}", "x", "ns", true); err == nil {
		t.Fatal("per-namespace layout without {namespace} accepted")
	}
	if _, err := Name("nosuchdb", "", "x", "", "meta"); err == nil {
		t.Fatal("unknown kind accepted")
	}
}
