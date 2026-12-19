// Package naming turns the configured name templates into table, collection,
// index and key names that are valid in each kind of database.
//
// A template may use {prefix}, {namespace} and {object}. The object is one of
// contexts, chunks, index, meta and nodes. The result is cleaned for the
// target: characters the database does not accept become '_', the case
// follows the database's convention, a leading digit or underscore gets a
// letter in front, and a name longer than the database allows is shortened
// and given a hash suffix, so two different long names never collapse into
// one.
package naming

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// Objects a backend names.
const (
	Contexts = "contexts"
	Chunks   = "chunks"
	Index    = "index"
	Meta     = "meta"
	Nodes    = "nodes"
)

// Rule is what one kind of database accepts as a name.
type Rule struct {
	Max   int    // longest name in bytes
	Min   int    // shortest name in bytes
	Upper bool   // fold to upper case (otherwise lower case)
	Keep  string // characters accepted besides letters, digits and '_'
}

// Rules per backend kind. Lengths are the documented identifier limits,
// taking the oldest supported release where they differ.
var Rules = map[string]Rule{
	"postgres":      {Max: 63},
	"mysql":         {Max: 64},
	"oracle":        {Max: 30, Upper: true}, // 30 until 12.2; kept for compatibility
	"sqlserver":     {Max: 128},
	"sqlite":        {Max: 128},
	"cassandra":     {Max: 48},
	"mongodb":       {Max: 120},
	"redis":         {Max: 64, Keep: ":-."},
	"dynamodb":      {Max: 255, Min: 3, Keep: ".-"},
	"elasticsearch": {Max: 255, Keep: "-"},
}

// Default templates.
const (
	SharedTemplate       = "{prefix}_{object}"
	PerNamespaceTemplate = "{prefix}_{namespace}_{object}"
)

// Name expands template for one object and cleans the result for kind.
func Name(kind, template, prefix, namespace, object string) (string, error) {
	r, ok := Rules[kind]
	if !ok {
		return "", fmt.Errorf("no naming rule for backend kind %q", kind)
	}
	if template == "" {
		template = SharedTemplate
	}
	raw := strings.NewReplacer("{prefix}", prefix, "{namespace}", namespace, "{object}", object).Replace(template)
	if strings.Contains(raw, "{") || strings.Contains(raw, "}") {
		return "", fmt.Errorf("template %q: only {prefix}, {namespace} and {object} may be used", template)
	}
	return Clean(r, raw), nil
}

// Clean applies a rule to a raw name.
func Clean(r Rule, raw string) string {
	var b strings.Builder
	lastUnderscore := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c >= 'A' && c <= 'Z':
			c += 'a' - 'A'
		case strings.IndexByte(r.Keep, c) >= 0:
		default:
			c = '_'
		}
		if c == '_' && lastUnderscore {
			continue
		}
		lastUnderscore = c == '_'
		b.WriteByte(c)
	}
	s := strings.Trim(b.String(), "_")
	if s == "" || !(s[0] >= 'a' && s[0] <= 'z') {
		s = "t_" + s
	}
	for len(s) < r.Min {
		s += "_"
	}
	if len(s) > r.Max {
		sum := sha256.Sum256([]byte(s))
		s = strings.TrimRight(s[:r.Max-9], "_") + "_" + hex.EncodeToString(sum[:4])
	}
	if r.Upper {
		s = strings.ToUpper(s)
	}
	return s
}

// Layout names every object of one backend for one namespace.
type Layout struct {
	Contexts, Chunks, Index, Meta, Nodes string
}

// For returns the layout of a backend. With per-namespace layout the
// contexts, chunks and index objects carry the namespace.
func For(kind, template, prefix, namespace string, perNamespace bool) (Layout, error) {
	t := template
	if t == "" {
		t = SharedTemplate
		if perNamespace {
			t = PerNamespaceTemplate
		}
	}
	if perNamespace && !strings.Contains(t, "{namespace}") {
		return Layout{}, fmt.Errorf("template %q must contain {namespace} when tables are per namespace", t)
	}
	var l Layout
	var err error
	name := func(tmpl, obj string) string {
		if err != nil {
			return ""
		}
		var n string
		n, err = Name(kind, tmpl, prefix, namespace, obj)
		return n
	}
	l.Contexts = name(t, Contexts)
	l.Chunks = name(t, Chunks)
	l.Index = name(t, Index)
	// Meta and nodes are shared by all namespaces: the same template
	// without the namespace part.
	sharedT := strings.ReplaceAll(t, "{namespace}", "")
	l.Meta = name(sharedT, Meta)
	l.Nodes = name(sharedT, Nodes)
	return l, err
}
