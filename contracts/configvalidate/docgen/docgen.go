// Package docgen generates the web Config Reference TypeScript data module
// directly from proto/config/v1/*.proto descriptors, custom YAML doc options,
// and leading proto comments.
package docgen

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	configv1 "gitslice.io/gitslice/proto/config/v1"
)

// ConfigFileDocData is the generated documentation model for one .gitslice/*.yaml file.
type ConfigFileDocData struct {
	Filename     string                `json:"filename"`
	Slug         string                `json:"slug"`
	Title        string                `json:"title"`
	Summary      string                `json:"summary"`
	Resolution   string                `json:"resolution"`
	GuideSection string                `json:"guideSection,omitempty"`
	GuideLabel   string                `json:"guideLabel,omitempty"`
	ProtoFile    string                `json:"protoFile"`
	RootMessage  string                `json:"rootMessage"`
	Objects      []ConfigObjectDocData `json:"objects"`
}

// ConfigObjectDocData describes one YAML object/message table within a config file.
type ConfigObjectDocData struct {
	ID          string               `json:"id"`
	Path        string               `json:"path"`
	MessageName string               `json:"messageName"`
	Description string               `json:"description"`
	Fields      []ConfigFieldDocData `json:"fields"`
}

// ConfigFieldDocData describes one documented YAML key in a config object.
type ConfigFieldDocData struct {
	Key           string   `json:"key"`
	Type          string   `json:"type"`
	Required      bool     `json:"required,omitempty"`
	DefaultValue  string   `json:"defaultValue,omitempty"`
	AllowedValues []string `json:"allowedValues,omitempty"`
	Description   string   `json:"description"`
	RefObjectID   string   `json:"refObjectId,omitempty"`
}

// protoComments stores leading comments extracted from a .proto source file.
type protoComments struct {
	messages map[string]string            // message name -> comment
	fields   map[string]map[string]string // message name -> proto field name -> comment
	declared map[string]map[string]bool   // message name -> proto field name -> exists in .proto
}

var (
	reMessageDecl = regexp.MustCompile(`^message\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{`)
	reEnumDecl    = regexp.MustCompile(`^enum\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{`)
	reFieldDecl   = regexp.MustCompile(`^(?:repeated\s+|optional\s+)?(?:map<[^<>]+>|[A-Za-z0-9_.]+)\s+([a-zA-Z_][a-zA-Z0-9_]*)\s*=\s*\d+`)
)

// Extract builds the deterministic documentation model for every config schema
// registered in package gitslice.config.v1 that carries a file_doc option.
func Extract(protoDir string) ([]ConfigFileDocData, error) {
	// Ensure configv1 descriptors are linked and registered.
	_ = configv1.File_proto_config_v1_doc_options_proto
	_ = configv1.File_proto_config_v1_config_proto

	type rootEntry struct {
		fileDesc protoreflect.FileDescriptor
		msgDesc  protoreflect.MessageDescriptor
		fileDoc  *configv1.ConfigFileDoc
	}

	var roots []rootEntry
	protoregistry.GlobalFiles.RangeFilesByPackage("gitslice.config.v1", func(fd protoreflect.FileDescriptor) bool {
		msgs := fd.Messages()
		for i := 0; i < msgs.Len(); i++ {
			md := msgs.Get(i)
			doc := getFileDoc(md)
			if doc != nil {
				roots = append(roots, rootEntry{
					fileDesc: fd,
					msgDesc:  md,
					fileDoc:  doc,
				})
			}
		}
		return true
	})

	if len(roots) == 0 {
		return nil, fmt.Errorf("no proto messages with (file_doc) option found in package gitslice.config.v1")
	}

	sort.Slice(roots, func(i, j int) bool {
		fi, fj := roots[i].fileDoc.GetFilename(), roots[j].fileDoc.GetFilename()
		if fi != fj {
			if fi == "config.yaml" {
				return true
			}
			if fj == "config.yaml" {
				return false
			}
		}
		return fi < fj
	})

	out := make([]ConfigFileDocData, 0, len(roots))
	for _, r := range roots {
		protoPath := filepath.Join(protoDir, filepath.Base(r.fileDesc.Path()))
		comments, err := parseProtoComments(protoPath)
		if err != nil {
			return nil, fmt.Errorf("parse comments from %s: %w", protoPath, err)
		}
		if err := verifyProtoInSync(r.fileDesc, comments); err != nil {
			return nil, fmt.Errorf("%s out of sync with compiled .pb.go (run `make proto`): %w", r.fileDesc.Path(), err)
		}
		imports := r.fileDesc.Imports()
		for i := 0; i < imports.Len(); i++ {
			impPath := filepath.Join(protoDir, filepath.Base(imports.Get(i).Path()))
			if impPath == protoPath {
				continue
			}
			impComments, impErr := parseProtoComments(impPath)
			if impErr != nil {
				continue
			}
			for msgName, msgComment := range impComments.messages {
				if _, exists := comments.messages[msgName]; !exists {
					comments.messages[msgName] = msgComment
				}
			}
			for msgName, fieldMap := range impComments.fields {
				if _, exists := comments.fields[msgName]; !exists {
					comments.fields[msgName] = fieldMap
				}
			}
		}
		docData, err := buildConfigFileDoc(r.fileDesc, r.msgDesc, r.fileDoc, comments)
		if err != nil {
			return nil, fmt.Errorf("build docs for %s: %w", r.fileDoc.GetFilename(), err)
		}
		out = append(out, docData)
	}
	return out, nil
}

// GenerateTypeScript renders web/src/routes/doc/configReferenceData.generated.ts.
func GenerateTypeScript(protoDir string) ([]byte, error) {
	files, err := Extract(protoDir)
	if err != nil {
		return nil, err
	}

	var payloadBuf bytes.Buffer
	enc := json.NewEncoder(&payloadBuf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(files); err != nil {
		return nil, fmt.Errorf("marshal config doc data: %w", err)
	}
	payload := bytes.TrimRight(payloadBuf.Bytes(), "\n")

	var buf bytes.Buffer
	buf.WriteString("// Code generated by contracts/configvalidate/docgen from proto/config/v1/*.proto; DO NOT EDIT.\n")
	buf.WriteString("// Regenerate with: make proto (or cd contracts && go generate ./configvalidate)\n\n")
	buf.WriteString("export interface GeneratedConfigField {\n")
	buf.WriteString("  key: string;\n")
	buf.WriteString("  type: string;\n")
	buf.WriteString("  required?: boolean;\n")
	buf.WriteString("  defaultValue?: string;\n")
	buf.WriteString("  allowedValues?: string[];\n")
	buf.WriteString("  description: string;\n")
	buf.WriteString("  refObjectId?: string;\n")
	buf.WriteString("}\n\n")
	buf.WriteString("export interface GeneratedConfigObject {\n")
	buf.WriteString("  id: string;\n")
	buf.WriteString("  path: string;\n")
	buf.WriteString("  messageName: string;\n")
	buf.WriteString("  description: string;\n")
	buf.WriteString("  fields: GeneratedConfigField[];\n")
	buf.WriteString("}\n\n")
	buf.WriteString("export interface GeneratedConfigFile {\n")
	buf.WriteString("  filename: string;\n")
	buf.WriteString("  slug: string;\n")
	buf.WriteString("  title: string;\n")
	buf.WriteString("  summary: string;\n")
	buf.WriteString("  resolution: string;\n")
	buf.WriteString("  guideSection?: string;\n")
	buf.WriteString("  guideLabel?: string;\n")
	buf.WriteString("  protoFile: string;\n")
	buf.WriteString("  rootMessage: string;\n")
	buf.WriteString("  objects: GeneratedConfigObject[];\n")
	buf.WriteString("}\n\n")
	buf.WriteString("export const generatedConfigFiles: ReadonlyArray<GeneratedConfigFile> = ")
	buf.Write(payload)
	buf.WriteString(";\n")
	return buf.Bytes(), nil
}

func buildConfigFileDoc(
	fd protoreflect.FileDescriptor,
	root protoreflect.MessageDescriptor,
	fileDoc *configv1.ConfigFileDoc,
	comments *protoComments,
) (ConfigFileDocData, error) {
	if strings.TrimSpace(fileDoc.GetFilename()) == "" || strings.TrimSpace(fileDoc.GetSlug()) == "" {
		return ConfigFileDocData{}, fmt.Errorf("file_doc on %s must set filename and slug", root.Name())
	}

	rootSummary := cleanRootSummary(string(root.Name()), fileDoc.GetFilename(), comments.messages[string(root.Name())])
	if rootSummary == "" {
		return ConfigFileDocData{}, fmt.Errorf("root message %s is missing a leading doc comment", root.Name())
	}

	type queueItem struct {
		msg  protoreflect.MessageDescriptor
		path string
	}

	slug := fileDoc.GetSlug()
	objectIDFor := func(msg protoreflect.MessageDescriptor) string {
		return slug + "-" + strings.ToLower(string(msg.Name()))
	}

	// First pass: discover reachable non-inlined nested messages in deterministic order
	// so fields can link to them via refObjectId.
	queued := map[string]bool{string(root.Name()): true}
	queue := []queueItem{{msg: root, path: "Top-level"}}
	ordered := []queueItem{}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		ordered = append(ordered, cur)

		var collectDeps func(md protoreflect.MessageDescriptor, parentPath string, exclude map[string]bool)
		collectDeps = func(md protoreflect.MessageDescriptor, parentPath string, exclude map[string]bool) {
			fields := md.Fields()
			for i := 0; i < fields.Len(); i++ {
				f := fields.Get(i)
				if exclude[string(f.Name())] {
					continue
				}
				fdoc := getFieldDoc(f)
				if fdoc != nil && fdoc.GetInternal() {
					continue
				}
				if fdoc != nil && fdoc.GetInlineInParent() && f.Kind() == protoreflect.MessageKind && !f.IsList() && !f.IsMap() {
					subExcl := toSet(fdoc.GetExcludeFields())
					collectDeps(f.Message(), parentPath, subExcl)
					continue
				}
				target, childPath := fieldTargetMessage(f, parentPath, fdoc)
				if target == nil || target.FullName().Parent() != fd.Package() {
					continue
				}
				name := string(target.Name())
				if !queued[name] {
					queued[name] = true
					queue = append(queue, queueItem{msg: target, path: childPath})
				}
			}
		}
		collectDeps(cur.msg, cur.path, nil)
	}

	objects := make([]ConfigObjectDocData, 0, len(ordered))
	for _, item := range ordered {
		msgName := string(item.msg.Name())
		desc := strings.TrimSpace(comments.messages[msgName])
		if item.msg == root {
			desc = rootSummary
		} else {
			desc = cleanMessageDescription(msgName, desc)
		}
		if desc == "" {
			return ConfigFileDocData{}, fmt.Errorf("message %s is missing a leading doc comment", msgName)
		}

		fields, err := extractMessageFields(item.msg, comments, queued, objectIDFor, nil)
		if err != nil {
			return ConfigFileDocData{}, err
		}

		objects = append(objects, ConfigObjectDocData{
			ID:          objectIDFor(item.msg),
			Path:        item.path,
			MessageName: msgName,
			Description: desc,
			Fields:      fields,
		})
	}

	return ConfigFileDocData{
		Filename:     fileDoc.GetFilename(),
		Slug:         slug,
		Title:        fileDoc.GetTitle(),
		Summary:      rootSummary,
		Resolution:   fileDoc.GetResolution(),
		GuideSection: fileDoc.GetGuideSection(),
		GuideLabel:   fileDoc.GetGuideLabel(),
		ProtoFile:    fd.Path(),
		RootMessage:  string(root.Name()),
		Objects:      objects,
	}, nil
}

func extractMessageFields(
	md protoreflect.MessageDescriptor,
	comments *protoComments,
	knownObjects map[string]bool,
	objectIDFor func(protoreflect.MessageDescriptor) string,
	exclude map[string]bool,
) ([]ConfigFieldDocData, error) {
	msgName := string(md.Name())
	fields := md.Fields()
	var out []ConfigFieldDocData
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		protoName := string(f.Name())
		if exclude[protoName] {
			continue
		}
		fdoc := getFieldDoc(f)
		if fdoc != nil && fdoc.GetInternal() {
			continue
		}
		if fdoc != nil && fdoc.GetInlineInParent() {
			if f.Kind() != protoreflect.MessageKind || f.IsList() || f.IsMap() {
				return nil, fmt.Errorf("%s.%s: inline_in_parent is only supported on singular message fields", msgName, protoName)
			}
			inlined, err := extractMessageFields(f.Message(), comments, knownObjects, objectIDFor, toSet(fdoc.GetExcludeFields()))
			if err != nil {
				return nil, err
			}
			out = append(out, inlined...)
			continue
		}

		desc := strings.TrimSpace(comments.fields[msgName][protoName])
		if desc == "" {
			return nil, fmt.Errorf("field %s.%s is missing a leading doc comment", msgName, protoName)
		}

		yamlKey := protoName
		if fdoc != nil && strings.TrimSpace(fdoc.GetYamlName()) != "" {
			yamlKey = strings.TrimSpace(fdoc.GetYamlName())
		}

		yamlType := formatFieldType(f)
		if fdoc != nil && strings.TrimSpace(fdoc.GetYamlType()) != "" {
			yamlType = strings.TrimSpace(fdoc.GetYamlType())
		}

		var refObjectID string
		if target, _ := fieldTargetMessage(f, "", fdoc); target != nil && knownObjects[string(target.Name())] {
			refObjectID = objectIDFor(target)
		}

		entry := ConfigFieldDocData{
			Key:         yamlKey,
			Type:        yamlType,
			Description: desc,
			RefObjectID: refObjectID,
		}
		if fdoc != nil {
			entry.Required = fdoc.GetRequired()
			entry.DefaultValue = fdoc.GetDefaultValue()
			if len(fdoc.GetAllowedValues()) > 0 {
				entry.AllowedValues = append([]string(nil), fdoc.GetAllowedValues()...)
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

func fieldTargetMessage(f protoreflect.FieldDescriptor, parentPath string, fdoc *configv1.ConfigFieldDoc) (protoreflect.MessageDescriptor, string) {
	key := string(f.Name())
	if fdoc != nil && strings.TrimSpace(fdoc.GetYamlName()) != "" {
		key = strings.TrimSpace(fdoc.GetYamlName())
	}
	prefix := ""
	if parentPath != "" && parentPath != "Top-level" {
		prefix = parentPath + "."
	}

	if f.IsMap() {
		val := f.MapValue()
		if val.Kind() == protoreflect.MessageKind {
			return val.Message(), prefix + key + ".<name>"
		}
		return nil, ""
	}
	if f.IsList() {
		if f.Kind() == protoreflect.MessageKind {
			return f.Message(), prefix + key + "[]"
		}
		return nil, ""
	}
	if f.Kind() == protoreflect.MessageKind {
		return f.Message(), prefix + key
	}
	return nil, ""
}

func formatFieldType(f protoreflect.FieldDescriptor) string {
	if f.IsMap() {
		return fmt.Sprintf("map<%s, %s>", scalarTypeName(f.MapKey()), scalarTypeName(f.MapValue()))
	}
	base := scalarTypeName(f)
	if f.IsList() {
		return base + "[]"
	}
	return base
}

func scalarTypeName(f protoreflect.FieldDescriptor) string {
	switch f.Kind() {
	case protoreflect.BoolKind:
		return "boolean"
	case protoreflect.StringKind:
		return "string"
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Uint32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Uint64Kind,
		protoreflect.Fixed32Kind, protoreflect.Fixed64Kind, protoreflect.Sfixed32Kind, protoreflect.Sfixed64Kind:
		return "integer"
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return "number"
	case protoreflect.BytesKind:
		return "bytes"
	case protoreflect.EnumKind:
		return string(f.Enum().Name())
	case protoreflect.MessageKind:
		return string(f.Message().Name())
	default:
		return f.Kind().String()
	}
}

func getFileDoc(md protoreflect.MessageDescriptor) *configv1.ConfigFileDoc {
	opts := md.Options()
	if opts == nil || !proto.HasExtension(opts, configv1.E_FileDoc) {
		return nil
	}
	val, _ := proto.GetExtension(opts, configv1.E_FileDoc).(*configv1.ConfigFileDoc)
	return val
}

func getFieldDoc(fd protoreflect.FieldDescriptor) *configv1.ConfigFieldDoc {
	opts := fd.Options()
	if opts == nil || !proto.HasExtension(opts, configv1.E_FieldDoc) {
		return nil
	}
	val, _ := proto.GetExtension(opts, configv1.E_FieldDoc).(*configv1.ConfigFieldDoc)
	return val
}

func cleanRootSummary(msgName, filename, raw string) string {
	trimmed := strings.TrimSpace(raw)
	prefix := fmt.Sprintf("%s is the canonical schema for .gitslice/%s.", msgName, filename)
	if strings.HasPrefix(trimmed, prefix) {
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		if rest != "" {
			return rest
		}
	}
	return trimmed
}

func cleanMessageDescription(msgName, raw string) string {
	trimmed := strings.TrimSpace(raw)
	for _, verb := range []string{" is ", " defines ", " describes ", " declares "} {
		prefix := msgName + verb
		if strings.HasPrefix(trimmed, prefix) {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			if len(rest) > 0 {
				return strings.ToUpper(rest[:1]) + rest[1:]
			}
		}
	}
	if strings.HasPrefix(trimmed, msgName+" ") {
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, msgName+" "))
		if len(rest) > 0 {
			return strings.ToUpper(rest[:1]) + rest[1:]
		}
	}
	return trimmed
}

func toSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]bool, len(items))
	for _, s := range items {
		out[s] = true
	}
	return out
}

func parseProtoComments(path string) (*protoComments, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	res := &protoComments{
		messages: map[string]string{},
		fields:   map[string]map[string]string{},
		declared: map[string]map[string]bool{},
	}

	var pending []string
	var curMsg string
	braceDepth := 0
	msgDepth := 0
	inOptionBlock := false

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		if strings.HasPrefix(line, "//") {
			text := strings.TrimSpace(strings.TrimPrefix(line, "//"))
			if text != "" {
				pending = append(pending, text)
			}
			continue
		}

		if line == "" {
			pending = nil
			continue
		}

		// Strip inline trailing comments for brace / declaration matching.
		code := line
		if idx := strings.Index(code, "//"); idx >= 0 {
			code = strings.TrimSpace(code[:idx])
		}

		if curMsg == "" {
			if m := reMessageDecl.FindStringSubmatch(code); m != nil {
				curMsg = m[1]
				res.messages[curMsg] = strings.Join(pending, " ")
				res.fields[curMsg] = map[string]string{}
				res.declared[curMsg] = map[string]bool{}
				pending = nil
				braceDepth += strings.Count(code, "{") - strings.Count(code, "}")
				msgDepth = braceDepth
				if braceDepth == 0 {
					curMsg = ""
				}
				continue
			}
			if reEnumDecl.MatchString(code) {
				pending = nil
				braceDepth += strings.Count(code, "{") - strings.Count(code, "}")
				continue
			}
			pending = nil
			braceDepth += strings.Count(code, "{") - strings.Count(code, "}")
			continue
		}

		// Inside a top-level message body.
		if inOptionBlock {
			braceDepth += strings.Count(code, "{") - strings.Count(code, "}")
			if braceDepth <= msgDepth && strings.Contains(code, ";") {
				inOptionBlock = false
			}
			if braceDepth < msgDepth {
				curMsg = ""
				msgDepth = 0
			}
			pending = nil
			continue
		}

		if strings.HasPrefix(code, "option ") {
			braceDepth += strings.Count(code, "{") - strings.Count(code, "}")
			if !strings.Contains(code, ";") {
				inOptionBlock = true
			}
			pending = nil
			continue
		}

		if braceDepth == msgDepth {
			if m := reFieldDecl.FindStringSubmatch(code); m != nil {
				fieldName := m[1]
				res.declared[curMsg][fieldName] = true
				if len(pending) > 0 {
					res.fields[curMsg][fieldName] = strings.Join(pending, " ")
				}
				pending = nil
			} else {
				pending = nil
			}
		} else {
			pending = nil
		}

		braceDepth += strings.Count(code, "{") - strings.Count(code, "}")
		if braceDepth < msgDepth {
			curMsg = ""
			msgDepth = 0
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return res, nil
}

func verifyProtoInSync(fd protoreflect.FileDescriptor, comments *protoComments) error {
	msgs := fd.Messages()
	compiledMsgs := map[string]bool{}
	for i := 0; i < msgs.Len(); i++ {
		md := msgs.Get(i)
		msgName := string(md.Name())
		compiledMsgs[msgName] = true
		declaredFields, ok := comments.declared[msgName]
		if !ok {
			return fmt.Errorf("compiled message %s not found in .proto source", msgName)
		}
		compiledFields := map[string]bool{}
		fields := md.Fields()
		for j := 0; j < fields.Len(); j++ {
			fn := string(fields.Get(j).Name())
			compiledFields[fn] = true
			if !declaredFields[fn] {
				return fmt.Errorf("compiled field %s.%s not found in .proto source", msgName, fn)
			}
		}
		for fn := range declaredFields {
			if !compiledFields[fn] {
				return fmt.Errorf("proto field %s.%s missing from compiled .pb.go", msgName, fn)
			}
		}
	}
	for msgName := range comments.declared {
		if !compiledMsgs[msgName] {
			return fmt.Errorf("proto message %s missing from compiled .pb.go", msgName)
		}
	}
	return nil
}
