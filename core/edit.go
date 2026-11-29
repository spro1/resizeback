package core

import (
	"bytes"
	"fmt"
	"io"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// Set changes one scalar at path in YAML text. It does not re-serialize: it splices the original
// bytes, so comments, blank lines, indentation and key order stay exactly as they were.
// A missing key is added as a block under its nearest existing ancestor.
// Where the path crosses a list, it picks the item whose name equals the path element.
// It fails unless the result differs from the input at path and nowhere else.
func Set(src []byte, path []string, value string) ([]byte, error) {
	return setDoc(src, func(map[string]any) bool { return true }, path, value)
}

// setDoc applies Set to the first document that match accepts.
func setDoc(src []byte, match func(map[string]any) bool, path []string, value string) ([]byte, error) {
	name := strings.Join(path, ".")
	nodes, before, err := decodeAll(src)
	if err != nil {
		return nil, err
	}
	idx := -1
	for i, d := range before {
		if match(d) {
			idx = i
			break
		}
	}
	var node *yaml.Node
	switch {
	case idx >= 0:
		node = nodes[idx]
	case len(before) == 0: // empty file, or comments only
		before, idx = []map[string]any{{}}, 0
	default:
		return nil, fmt.Errorf("%s: no matching document", name)
	}
	out, err := set(string(src), node, path, value)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	_, after, err := decodeAll([]byte(out))
	if err != nil {
		return nil, fmt.Errorf("%s: the edit does not produce YAML: %w", name, err)
	}
	if len(after) != len(before) {
		return nil, fmt.Errorf("%s: the edit changes the number of documents", name)
	}
	if got := fmt.Sprint(dig(after[idx], path...)); got != value {
		return nil, fmt.Errorf("%s: value after the edit is %q, want %q", name, got, value)
	}
	// Quoting changes the type (1 versus "1"), so both sides are compared as strings.
	setPath(before[idx], path, value)
	setPath(after[idx], path, value)
	if !reflect.DeepEqual(before, after) {
		return nil, fmt.Errorf("%s: the edit changes other values too", name)
	}
	return []byte(out), nil
}

// decodeAll returns each document's node (for positions) and value.
func decodeAll(src []byte) ([]*yaml.Node, []map[string]any, error) {
	var nodes []*yaml.Node
	var docs []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(src))
	for {
		var n yaml.Node
		if err := dec.Decode(&n); err == io.EOF {
			return nodes, docs, nil
		} else if err != nil {
			return nil, nil, err
		}
		m := map[string]any{}
		if err := n.Decode(&m); err != nil {
			return nil, nil, err
		}
		if m == nil {
			m = map[string]any{}
		}
		nodes, docs = append(nodes, &n), append(docs, m)
	}
}

func set(src string, doc *yaml.Node, path []string, value string) (string, error) {
	lines := strings.SplitAfter(src, "\n")
	eol := "\n"
	if strings.Contains(src, "\r\n") {
		eol = "\r\n"
	}
	if doc == nil || len(doc.Content) == 0 {
		return insert(lines, len(lines), 0, path, value, eol), nil
	}
	cur := doc.Content[0]
	for i, key := range path {
		if cur.Kind == yaml.SequenceNode { // pick the item by name
			var item *yaml.Node
			for _, it := range cur.Content {
				for j := 0; it.Kind == yaml.MappingNode && j+1 < len(it.Content); j += 2 {
					if it.Content[j].Value == "name" && it.Content[j+1].Value == key {
						item = it
					}
				}
			}
			if item == nil {
				return "", fmt.Errorf("no list item named %q", key)
			}
			cur = item
			continue
		}
		if cur.Kind != yaml.MappingNode {
			return "", fmt.Errorf("parent of %q is not a mapping", key)
		}
		var k, v *yaml.Node
		for j := 0; j+1 < len(cur.Content); j += 2 {
			if cur.Content[j].Value == key {
				k, v = cur.Content[j], cur.Content[j+1]
			}
		}
		last := i == len(path)-1
		flow := cur.Style&yaml.FlowStyle != 0

		if k == nil { // missing key: append the rest of the path as a block at the end of this mapping
			if flow || len(cur.Content) == 0 {
				return "", fmt.Errorf("will not add a key inside a flow mapping ({...})")
			}
			indent := cur.Content[0].Column - 1
			return insert(lines, endOfBlock(lines, cur.Content[len(cur.Content)-2].Line-1, indent), indent, path[i:], value, eol), nil
		}

		empty := (v.Kind == yaml.ScalarNode && v.Tag == "!!null") || (v.Kind == yaml.MappingNode && len(v.Content) == 0)
		if empty { // `key:`, `key: {}`, `key: null`: rewrite the key line and hang a block under it
			if flow {
				return "", fmt.Errorf("will not fill an empty value inside a flow mapping ({...})")
			}
			line := lines[k.Line-1]
			head := line[:k.Column-1] + key + ":"
			if !strings.HasPrefix(line, head) {
				return "", fmt.Errorf("cannot parse the key on line %d", k.Line)
			}
			rest, comment := strings.TrimSpace(line[len(head):]), ""
			if c := strings.Index(rest, "#"); c >= 0 {
				rest, comment = strings.TrimSpace(rest[:c]), " "+rest[c:]
			}
			switch strings.ReplaceAll(rest, " ", "") {
			case "", "{}", "null", "~":
			default:
				return "", fmt.Errorf("cannot parse the value on line %d", k.Line)
			}
			if last {
				lines[k.Line-1] = head + " " + value + comment + eol
				return strings.Join(lines, ""), nil
			}
			lines[k.Line-1] = head + comment + eol
			return insert(lines, k.Line, k.Column-1+2, path[i+1:], value, eol), nil
		}

		if last {
			return splice(lines, v, value)
		}
		cur = v
	}
	return "", fmt.Errorf("empty path")
}

// splice replaces an existing scalar token and keeps its quotes.
func splice(lines []string, v *yaml.Node, value string) (string, error) {
	if v.Kind != yaml.ScalarNode {
		return "", fmt.Errorf("value on line %d is not a scalar", v.Line)
	}
	line := lines[v.Line-1]
	start := v.Column - 1
	if start > len(line) {
		return "", fmt.Errorf("cannot locate the value on line %d", v.Line)
	}
	end := start + len(v.Value)
	switch {
	case v.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0:
		q := line[start]
		closing := strings.IndexByte(line[start+1:], q)
		if closing < 0 {
			return "", fmt.Errorf("cannot parse the quotes on line %d", v.Line)
		}
		start, end = start+1, start+1+closing
	case v.Style != 0 || end > len(line) || line[start:end] != v.Value:
		return "", fmt.Errorf("cannot parse the value on line %d", v.Line)
	}
	// A comment after the value stays in its column: pad or trim the spaces before it by the
	// change in length, keeping at least one.
	tail := line[end:]
	quote := ""
	if v.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
		quote, tail = tail[:1], tail[1:]
	}
	if gap := len(tail) - len(strings.TrimLeft(tail, " ")); gap > 0 && strings.HasPrefix(tail[gap:], "#") {
		tail = strings.Repeat(" ", max(1, gap-(len(value)-(end-start)))) + tail[gap:]
	}
	lines[v.Line-1] = line[:start] + value + quote + tail
	return strings.Join(lines, ""), nil
}

// endOfBlock returns the line index just past the value that starts on line lastKey (0-based).
// Deeper-indented lines belong to it, and so do list items ("- ") at the same depth.
func endOfBlock(lines []string, lastKey, indent int) int {
	end := lastKey
	for j := lastKey + 1; j < len(lines); j++ {
		t := strings.TrimLeft(lines[j], " ")
		if strings.TrimSpace(t) == "" || strings.HasPrefix(t, "#") {
			continue
		}
		in := len(lines[j]) - len(t)
		if in > indent || (in == indent && strings.HasPrefix(t, "-")) {
			end = j
			continue
		}
		break
	}
	return end + 1
}

// insert puts path as a nested block before lines[at].
func insert(lines []string, at, indent int, path []string, value, eol string) string {
	var b strings.Builder
	for i, key := range path {
		b.WriteString(strings.Repeat(" ", indent+2*i) + key + ":")
		if i == len(path)-1 {
			b.WriteString(" " + value)
		}
		b.WriteString(eol)
	}
	head := strings.Join(lines[:at], "")
	if head != "" && !strings.HasSuffix(head, "\n") {
		head += eol
	}
	return head + b.String() + strings.Join(lines[at:], "")
}
