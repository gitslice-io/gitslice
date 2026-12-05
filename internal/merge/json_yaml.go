package merge

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

// ---------------------------------------------------------------------------
// JSON key-level 3-way merge (ordered, strict RFC 8259, exact json.Number)
// ---------------------------------------------------------------------------

type jsonKind int

const (
	jsonScalar jsonKind = iota
	jsonObject
	jsonArray
)

type jsonMember struct {
	key string
	val *jsonNode
}

type jsonNode struct {
	kind    jsonKind
	scalar  any // nil, bool, json.Number, string
	members []jsonMember
	items   []*jsonNode
}

func mergeJSON(base, ours, theirs []byte) ([]byte, bool) {
	bNode, ok := parseOrderedJSON(base)
	if !ok {
		return nil, false
	}
	oNode, ok := parseOrderedJSON(ours)
	if !ok {
		return nil, false
	}
	tNode, ok := parseOrderedJSON(theirs)
	if !ok {
		return nil, false
	}
	merged, ok := mergeJSONNode(bNode, oNode, tNode)
	if !ok {
		return nil, false
	}

	indent := detectJSONIndent(base)
	var buf bytes.Buffer
	if !encodeOrderedJSON(&buf, merged, indent, 0) {
		return nil, false
	}
	if len(base) == 0 || base[len(base)-1] == '\n' {
		buf.WriteByte('\n')
	}
	out := buf.Bytes()
	if !json.Valid(out) {
		return nil, false
	}
	return out, true
}

func parseOrderedJSON(data []byte) (*jsonNode, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	node, ok := parseJSONValue(dec)
	if !ok {
		return nil, false
	}
	// Reject trailing tokens after root value.
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return node, true
}

func parseJSONValue(dec *json.Decoder) (*jsonNode, bool) {
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	return parseJSONToken(dec, tok)
}

func parseJSONToken(dec *json.Decoder, tok json.Token) (*jsonNode, bool) {
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			seen := map[string]struct{}{}
			var members []jsonMember
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, false
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, false
				}
				if _, dup := seen[key]; dup {
					// Duplicate keys are ambiguous; fail safe.
					return nil, false
				}
				seen[key] = struct{}{}
				val, ok := parseJSONValue(dec)
				if !ok {
					return nil, false
				}
				members = append(members, jsonMember{key: key, val: val})
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim('}') {
				return nil, false
			}
			return &jsonNode{kind: jsonObject, members: members}, true

		case '[':
			var items []*jsonNode
			for dec.More() {
				item, ok := parseJSONValue(dec)
				if !ok {
					return nil, false
				}
				items = append(items, item)
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim(']') {
				return nil, false
			}
			return &jsonNode{kind: jsonArray, items: items}, true

		default:
			return nil, false
		}
	default:
		return &jsonNode{kind: jsonScalar, scalar: v}, true
	}
}

func jsonEqual(a, b *jsonNode) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case jsonScalar:
		return a.scalar == b.scalar
	case jsonArray:
		if len(a.items) != len(b.items) {
			return false
		}
		for i := range a.items {
			if !jsonEqual(a.items[i], b.items[i]) {
				return false
			}
		}
		return true
	case jsonObject:
		if len(a.members) != len(b.members) {
			return false
		}
		bm := make(map[string]*jsonNode, len(b.members))
		for _, m := range b.members {
			bm[m.key] = m.val
		}
		for _, m := range a.members {
			bv, ok := bm[m.key]
			if !ok || !jsonEqual(m.val, bv) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func mergeJSONNode(base, ours, theirs *jsonNode) (*jsonNode, bool) {
	if jsonEqual(ours, theirs) {
		return ours, true
	}
	if jsonEqual(base, ours) {
		return theirs, true
	}
	if jsonEqual(base, theirs) {
		return ours, true
	}
	if base.kind != jsonObject || ours.kind != jsonObject || theirs.kind != jsonObject {
		return nil, false
	}

	bMap := make(map[string]*jsonNode, len(base.members))
	for _, m := range base.members {
		bMap[m.key] = m.val
	}
	oMap := make(map[string]*jsonNode, len(ours.members))
	for _, m := range ours.members {
		oMap[m.key] = m.val
	}
	tMap := make(map[string]*jsonNode, len(theirs.members))
	for _, m := range theirs.members {
		tMap[m.key] = m.val
	}

	var merged []jsonMember
	handled := map[string]struct{}{}

	// Emit keys in theirs's order (base + theirs additions).
	for _, tm := range theirs.members {
		k := tm.key
		handled[k] = struct{}{}
		bv, inB := bMap[k]
		ov, inO := oMap[k]
		tv := tm.val

		switch {
		case inB && inO:
			mv, ok := mergeJSONNode(bv, ov, tv)
			if !ok {
				return nil, false
			}
			merged = append(merged, jsonMember{key: k, val: mv})
		case inB && !inO:
			// Deleted by ours; only safe if theirs did not modify it.
			if !jsonEqual(bv, tv) {
				return nil, false
			}
		case !inB && !inO:
			// Added by theirs only.
			merged = append(merged, jsonMember{key: k, val: tv})
		case !inB && inO:
			// Added by both sides; safe only if identical.
			if !jsonEqual(ov, tv) {
				return nil, false
			}
			merged = append(merged, jsonMember{key: k, val: ov})
		}
	}

	// Process remaining keys present in ours (ours additions or keys deleted by theirs).
	for _, om := range ours.members {
		k := om.key
		if _, done := handled[k]; done {
			continue
		}
		handled[k] = struct{}{}
		bv, inB := bMap[k]
		if inB {
			// Deleted by theirs; only safe if ours did not modify it.
			if !jsonEqual(bv, om.val) {
				return nil, false
			}
			continue
		}
		// Added by ours only.
		merged = append(merged, jsonMember{key: k, val: om.val})
	}

	return &jsonNode{kind: jsonObject, members: merged}, true
}

func detectJSONIndent(data []byte) string {
	lines := strings.Split(string(data), "\n")
	if len(lines) <= 1 {
		return ""
	}
	for _, line := range lines[1:] {
		if len(line) == 0 {
			continue
		}
		if line[0] == '\t' {
			return "\t"
		}
		if line[0] == ' ' {
			n := 0
			for n < len(line) && line[n] == ' ' {
				n++
			}
			if n > 0 && n <= 8 {
				return strings.Repeat(" ", n)
			}
		}
	}
	return "  "
}

func encodeOrderedJSON(buf *bytes.Buffer, n *jsonNode, indent string, depth int) bool {
	switch n.kind {
	case jsonScalar:
		switch v := n.scalar.(type) {
		case nil:
			buf.WriteString("null")
		case bool:
			if v {
				buf.WriteString("true")
			} else {
				buf.WriteString("false")
			}
		case json.Number:
			buf.WriteString(v.String())
		case string:
			raw, err := json.Marshal(v)
			if err != nil {
				return false
			}
			buf.Write(raw)
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				return false
			}
			buf.Write(raw)
		}
		return true

	case jsonArray:
		if len(n.items) == 0 {
			buf.WriteString("[]")
			return true
		}
		buf.WriteByte('[')
		for i, item := range n.items {
			if i > 0 {
				buf.WriteByte(',')
			}
			if indent != "" {
				buf.WriteByte('\n')
				buf.WriteString(strings.Repeat(indent, depth+1))
			}
			if !encodeOrderedJSON(buf, item, indent, depth+1) {
				return false
			}
		}
		if indent != "" {
			buf.WriteByte('\n')
			buf.WriteString(strings.Repeat(indent, depth))
		}
		buf.WriteByte(']')
		return true

	case jsonObject:
		if len(n.members) == 0 {
			buf.WriteString("{}")
			return true
		}
		buf.WriteByte('{')
		for i, m := range n.members {
			if i > 0 {
				buf.WriteByte(',')
			}
			if indent != "" {
				buf.WriteByte('\n')
				buf.WriteString(strings.Repeat(indent, depth+1))
			}
			keyBytes, err := json.Marshal(m.key)
			if err != nil {
				return false
			}
			buf.Write(keyBytes)
			if indent != "" {
				buf.WriteString(": ")
			} else {
				buf.WriteByte(':')
			}
			if !encodeOrderedJSON(buf, m.val, indent, depth+1) {
				return false
			}
		}
		if indent != "" {
			buf.WriteByte('\n')
			buf.WriteString(strings.Repeat(indent, depth))
		}
		buf.WriteByte('}')
		return true

	default:
		return false
	}
}

// ---------------------------------------------------------------------------
// YAML mapping key-level 3-way merge (gopkg.in/yaml.v3 Node tree)
// ---------------------------------------------------------------------------

func mergeYAML(base, ours, theirs []byte) ([]byte, bool) {
	bDoc, ok := parseSingleYAMLDoc(base)
	if !ok {
		return nil, false
	}
	oDoc, ok := parseSingleYAMLDoc(ours)
	if !ok {
		return nil, false
	}
	tDoc, ok := parseSingleYAMLDoc(theirs)
	if !ok {
		return nil, false
	}
	if hasUnsafeYAMLConstructs(bDoc) || hasUnsafeYAMLConstructs(oDoc) || hasUnsafeYAMLConstructs(tDoc) {
		return nil, false
	}

	bRoot := yamlDocRoot(bDoc)
	oRoot := yamlDocRoot(oDoc)
	tRoot := yamlDocRoot(tDoc)
	if bRoot == nil || oRoot == nil || tRoot == nil {
		return nil, false
	}

	mergedRoot, ok := mergeYAMLNode(bRoot, oRoot, tRoot)
	if !ok {
		return nil, false
	}

	outDoc := &yaml.Node{
		Kind:        yaml.DocumentNode,
		HeadComment: pickYAMLComment(bDoc.HeadComment, oDoc.HeadComment, tDoc.HeadComment),
		FootComment: pickYAMLComment(bDoc.FootComment, oDoc.FootComment, tDoc.FootComment),
		Content:     []*yaml.Node{mergedRoot},
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(detectYAMLIndent(base))
	if err := enc.Encode(outDoc); err != nil {
		_ = enc.Close()
		return nil, false
	}
	if err := enc.Close(); err != nil {
		return nil, false
	}

	out := buf.Bytes()
	// Self-verify the emitted YAML parses cleanly.
	var check yaml.Node
	if err := yaml.Unmarshal(out, &check); err != nil {
		return nil, false
	}
	return out, true
}

func parseSingleYAMLDoc(data []byte) (*yaml.Node, bool) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, false
	}
	// Reject multi-document YAML streams.
	var second yaml.Node
	if err := dec.Decode(&second); err != io.EOF {
		return nil, false
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, false
	}
	return &doc, true
}

func yamlDocRoot(doc *yaml.Node) *yaml.Node {
	if doc == nil || doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil
	}
	return doc.Content[0]
}

// hasUnsafeYAMLConstructs rejects anchors, aliases, merge keys ("<<"),
// non-scalar mapping keys, and duplicate keys within any mapping.
func hasUnsafeYAMLConstructs(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return true
	}
	if n.Kind == yaml.MappingNode {
		if len(n.Content)%2 != 0 {
			return true
		}
		seen := make(map[string]struct{}, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			v := n.Content[i+1]
			if k.Kind != yaml.ScalarNode || k.Tag == "!!merge" || k.Value == "<<" {
				return true
			}
			keyID := k.Tag + "\x00" + k.Value
			if _, dup := seen[keyID]; dup {
				return true
			}
			seen[keyID] = struct{}{}
			if hasUnsafeYAMLConstructs(k) || hasUnsafeYAMLConstructs(v) {
				return true
			}
		}
		return false
	}
	for _, child := range n.Content {
		if hasUnsafeYAMLConstructs(child) {
			return true
		}
	}
	return false
}

func yamlNodeEqual(a, b *yaml.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Kind != b.Kind || a.Tag != b.Tag {
		return false
	}
	switch a.Kind {
	case yaml.ScalarNode:
		return a.Value == b.Value
	case yaml.SequenceNode:
		if len(a.Content) != len(b.Content) {
			return false
		}
		for i := range a.Content {
			if !yamlNodeEqual(a.Content[i], b.Content[i]) {
				return false
			}
		}
		return true
	case yaml.MappingNode:
		if len(a.Content) != len(b.Content) {
			return false
		}
		bm := make(map[string]*yaml.Node, len(b.Content)/2)
		for i := 0; i+1 < len(b.Content); i += 2 {
			bm[b.Content[i].Tag+"\x00"+b.Content[i].Value] = b.Content[i+1]
		}
		for i := 0; i+1 < len(a.Content); i += 2 {
			bv, ok := bm[a.Content[i].Tag+"\x00"+a.Content[i].Value]
			if !ok || !yamlNodeEqual(a.Content[i+1], bv) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func cloneYAMLNode(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	cp := *n
	if len(n.Content) > 0 {
		cp.Content = make([]*yaml.Node, len(n.Content))
		for i, c := range n.Content {
			cp.Content[i] = cloneYAMLNode(c)
		}
	}
	return &cp
}

func pickYAMLComment(base, ours, theirs string) string {
	switch {
	case ours == theirs:
		return ours
	case base == ours:
		return theirs
	case base == theirs:
		return ours
	default:
		return theirs
	}
}

func mergeYAMLNode(base, ours, theirs *yaml.Node) (*yaml.Node, bool) {
	if yamlNodeEqual(ours, theirs) {
		return cloneYAMLNode(ours), true
	}
	if yamlNodeEqual(base, ours) {
		return cloneYAMLNode(theirs), true
	}
	if yamlNodeEqual(base, theirs) {
		return cloneYAMLNode(ours), true
	}
	if base.Kind != yaml.MappingNode || ours.Kind != yaml.MappingNode || theirs.Kind != yaml.MappingNode {
		return nil, false
	}

	type kv struct {
		key *yaml.Node
		val *yaml.Node
	}
	indexMap := func(m *yaml.Node) (map[string]kv, []string) {
		out := make(map[string]kv, len(m.Content)/2)
		order := make([]string, 0, len(m.Content)/2)
		for i := 0; i+1 < len(m.Content); i += 2 {
			id := m.Content[i].Tag + "\x00" + m.Content[i].Value
			out[id] = kv{key: m.Content[i], val: m.Content[i+1]}
			order = append(order, id)
		}
		return out, order
	}

	bMap, _ := indexMap(base)
	oMap, oOrder := indexMap(ours)
	tMap, tOrder := indexMap(theirs)

	merged := &yaml.Node{
		Kind:        yaml.MappingNode,
		Tag:         "!!map",
		Style:       base.Style,
		HeadComment: pickYAMLComment(base.HeadComment, ours.HeadComment, theirs.HeadComment),
		LineComment: pickYAMLComment(base.LineComment, ours.LineComment, theirs.LineComment),
		FootComment: pickYAMLComment(base.FootComment, ours.FootComment, theirs.FootComment),
	}

	handled := map[string]struct{}{}
	for _, id := range tOrder {
		handled[id] = struct{}{}
		tkv := tMap[id]
		bkv, inB := bMap[id]
		okv, inO := oMap[id]

		switch {
		case inB && inO:
			mv, ok := mergeYAMLNode(bkv.val, okv.val, tkv.val)
			if !ok {
				return nil, false
			}
			keyNode := cloneYAMLNode(tkv.key)
			if yamlNodeEqual(bkv.val, tkv.val) && !yamlNodeEqual(bkv.val, okv.val) {
				keyNode = cloneYAMLNode(okv.key)
			}
			merged.Content = append(merged.Content, keyNode, mv)
		case inB && !inO:
			// Deleted by ours; only safe if theirs left it unchanged.
			if !yamlNodeEqual(bkv.val, tkv.val) {
				return nil, false
			}
		case !inB && !inO:
			// Added by theirs only.
			merged.Content = append(merged.Content, cloneYAMLNode(tkv.key), cloneYAMLNode(tkv.val))
		case !inB && inO:
			// Added by both sides; safe only if identical.
			if !yamlNodeEqual(okv.val, tkv.val) {
				return nil, false
			}
			merged.Content = append(merged.Content, cloneYAMLNode(okv.key), cloneYAMLNode(okv.val))
		}
	}

	for _, id := range oOrder {
		if _, done := handled[id]; done {
			continue
		}
		handled[id] = struct{}{}
		okv := oMap[id]
		if bkv, inB := bMap[id]; inB {
			// Deleted by theirs; only safe if ours left it unchanged.
			if !yamlNodeEqual(bkv.val, okv.val) {
				return nil, false
			}
			continue
		}
		// Added by ours only.
		merged.Content = append(merged.Content, cloneYAMLNode(okv.key), cloneYAMLNode(okv.val))
	}

	return merged, true
}

func detectYAMLIndent(data []byte) int {
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		spaces := 0
		for spaces < len(line) && line[spaces] == ' ' {
			spaces++
		}
		if spaces >= 2 && spaces <= 8 {
			return spaces
		}
	}
	return 2
}
