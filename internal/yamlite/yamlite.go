// Package yamlite reads the subset of YAML that CtxVault configuration files use:
// block maps and sequences, flow lists, quoted and plain
// scalars, literal blocks and comments. Anchors, tags and multiple documents
// are rejected rather than guessed at.
package yamlite

import (
	"fmt"
	"strconv"
	"strings"
)

const nl = string(rune(10))

type parser struct {
	lines []string
	i     int
}

// Parse decodes data into map[string]any, []any, string, int64, float64, bool or nil.
func Parse(data []byte) (any, error) {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.TrimPrefix(text, "\xEF\xBB\xBF")
	p := &parser{lines: strings.Split(text, nl)}
	// A leading document marker is harmless; a second document is refused.
	content := false
	for i, line := range p.lines {
		t := strings.TrimSpace(stripComment(line))
		if t == "---" && content {
			return nil, fmt.Errorf("line %d: more than one document in a file is not supported", i+1)
		}
		if t != "" && t != "---" {
			content = true
		}
	}
	if _, _, ok := p.peek(); !ok {
		return map[string]any{}, nil
	}
	ind, _, _ := p.peek()
	v, err := p.node(ind)
	if err != nil {
		return nil, err
	}
	if _, _, ok := p.peek(); ok {
		return nil, p.errf("unexpected content (check indentation)")
	}
	return v, nil
}

func (p *parser) errf(format string, a ...any) error {
	return fmt.Errorf("line %d: %s", p.i+1, fmt.Sprintf(format, a...))
}

func stripComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t'):
			return s[:i]
		}
	}
	return s
}

func (p *parser) peek() (int, string, bool) {
	for p.i < len(p.lines) {
		t := strings.TrimRight(stripComment(p.lines[p.i]), " \t")
		if strings.TrimSpace(t) == "" || t == "---" {
			p.i++
			continue
		}
		ind := 0
		for ind < len(t) && t[ind] == ' ' {
			ind++
		}
		return ind, t[ind:], true
	}
	return 0, "", false
}

func isSeqItem(t string) bool { return t == "-" || strings.HasPrefix(t, "- ") }

func (p *parser) node(ind int) (any, error) {
	_, t, _ := p.peek()
	if strings.HasPrefix(t, "\t") {
		return nil, p.errf("tabs are not allowed for indentation")
	}
	if isSeqItem(t) {
		return p.seq(ind)
	}
	return p.mapping(ind)
}

// splitKey finds the "key:" prefix of a mapping line.
func splitKey(t string) (key, rest string, ok bool) {
	var quote byte
	for i := 0; i < len(t); i++ {
		c := t[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			if i != 0 {
				return "", "", false
			}
			quote = c
		case c == ':' && (i+1 == len(t) || t[i+1] == ' '):
			k := strings.TrimSpace(t[:i])
			if len(k) >= 2 && (k[0] == '"' || k[0] == '\'') && k[len(k)-1] == k[0] {
				k = k[1 : len(k)-1]
			}
			if k == "" {
				return "", "", false
			}
			return k, strings.TrimSpace(t[i+1:]), true
		}
	}
	return "", "", false
}

func (p *parser) mapping(ind int) (any, error) {
	out := map[string]any{}
	for {
		li, t, ok := p.peek()
		if !ok || li < ind {
			return out, nil
		}
		if li > ind {
			return nil, p.errf("unexpected indentation")
		}
		if isSeqItem(t) {
			return nil, p.errf("sequence item where a key was expected")
		}
		key, rest, ok := splitKey(t)
		if !ok {
			return nil, p.errf("expected \"key: value\", got %q", t)
		}
		if _, dup := out[key]; dup {
			return nil, p.errf("duplicate key %q", key)
		}
		switch {
		case rest == "":
			p.i++
			ni, nt, nok := p.peek()
			switch {
			case nok && ni > ind:
				v, err := p.node(ni)
				if err != nil {
					return nil, err
				}
				out[key] = v
			case nok && ni == ind && isSeqItem(nt):
				v, err := p.seq(ind)
				if err != nil {
					return nil, err
				}
				out[key] = v
			default:
				out[key] = nil
			}
		case rest[0] == '|' || rest[0] == '>':
			p.i++
			out[key] = p.block(ind, rest)
		case rest[0] == '&' || rest[0] == '*' || rest[0] == '!':
			return nil, p.errf("anchors, aliases and tags are not supported")
		default:
			v, err := p.inline(rest)
			if err != nil {
				return nil, err
			}
			p.i++
			out[key] = v
		}
	}
}

func (p *parser) block(ind int, header string) string {
	var body []string
	blockInd := -1
	for p.i < len(p.lines) {
		raw := strings.TrimRight(p.lines[p.i], " \t")
		if strings.TrimSpace(raw) == "" {
			body = append(body, "")
			p.i++
			continue
		}
		li := 0
		for li < len(raw) && raw[li] == ' ' {
			li++
		}
		if li <= ind {
			break
		}
		if blockInd < 0 {
			blockInd = li
		}
		if li < blockInd {
			break
		}
		body = append(body, raw[blockInd:])
		p.i++
	}
	for len(body) > 0 && body[len(body)-1] == "" {
		body = body[:len(body)-1]
	}
	sep := "\n"
	if header[0] == '>' {
		sep = " "
	}
	s := strings.Join(body, sep)
	if !strings.HasSuffix(header, "-") && s != "" {
		s += "\n"
	}
	return s
}

func (p *parser) seq(ind int) (any, error) {
	out := []any{}
	for {
		li, t, ok := p.peek()
		if !ok || li < ind || (li == ind && !isSeqItem(t)) {
			return out, nil
		}
		if li > ind {
			return nil, p.errf("unexpected indentation")
		}
		rest := strings.TrimLeft(t[1:], " ")
		if rest == "" {
			p.i++
			ni, _, nok := p.peek()
			if nok && ni > ind {
				v, err := p.node(ni)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			} else {
				out = append(out, nil)
			}
			continue
		}
		if _, _, isMap := splitKey(rest); isMap && rest[0] != '[' && rest[0] != '{' {
			// "- key: value" opens a mapping whose keys align with "key".
			inner := ind + (len(t) - len(rest))
			p.lines[p.i] = strings.Repeat(" ", inner) + rest
			v, err := p.mapping(inner)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			continue
		}
		v, err := p.inline(rest)
		if err != nil {
			return nil, err
		}
		p.i++
		out = append(out, v)
	}
}

func (p *parser) inline(s string) (any, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "{}":
		return map[string]any{}, nil
	case strings.HasPrefix(s, "["):
		if !strings.HasSuffix(s, "]") {
			return nil, p.errf("unterminated flow list")
		}
		parts, err := splitFlow(s[1 : len(s)-1])
		if err != nil {
			return nil, p.errf("%v", err)
		}
		out := make([]any, 0, len(parts))
		for _, part := range parts {
			v, err := p.inline(part)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case strings.HasPrefix(s, "{"):
		if !strings.HasSuffix(s, "}") {
			return nil, p.errf("unterminated flow map")
		}
		parts, err := splitFlow(s[1 : len(s)-1])
		if err != nil {
			return nil, p.errf("%v", err)
		}
		out := map[string]any{}
		for _, part := range parts {
			k, rest, ok := splitKey(part)
			if !ok {
				return nil, p.errf("bad flow map entry %q", part)
			}
			v, err := p.inline(rest)
			if err != nil {
				return nil, err
			}
			out[k] = v
		}
		return out, nil
	}
	return scalar(s)
}

func splitFlow(s string) ([]string, error) {
	var parts []string
	var quote byte
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
		case c == ',' && depth == 0:
			parts = append(parts, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
	}
	if quote != 0 || depth != 0 {
		return nil, fmt.Errorf("unbalanced flow collection")
	}
	if last := strings.TrimSpace(s[start:]); last != "" {
		parts = append(parts, last)
	}
	return parts, nil
}

func scalar(s string) (any, error) {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		v, err := strconv.Unquote(s)
		if err != nil {
			return nil, fmt.Errorf("bad double-quoted string %s", s)
		}
		return v, nil
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	}
	switch s {
	case "", "~", "null", "Null", "NULL":
		return nil, nil
	case "true", "True", "TRUE":
		return true, nil
	case "false", "False", "FALSE":
		return false, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, nil
	}
	if c := s[0]; (c >= '0' && c <= '9') || c == '-' || c == '.' {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f, nil
		}
	}
	return s, nil
}
