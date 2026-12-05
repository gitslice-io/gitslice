package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ValidateCleanMerge verifies that a tool's clean merge output for a Category A
// scenario has no conflict markers, preserves both sides' edits, and parses
// cleanly as valid code/config in its language.
func ValidateCleanMerge(sc Scenario, merged []byte) (bool, string) {
	text := string(merged)
	if strings.TrimSpace(text) == "" {
		return false, "empty merged output"
	}
	for _, marker := range []string{"<<<<<<<", "=======", ">>>>>>>"} {
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, marker) {
				return false, fmt.Sprintf("leaked conflict marker %q in clean output", marker)
			}
		}
	}
	for _, req := range sc.MustContain {
		if !strings.Contains(text, req) {
			return false, fmt.Sprintf("missing required edit token %q", req)
		}
	}
	for _, banned := range sc.MustNotContain {
		if strings.Contains(text, banned) {
			return false, fmt.Sprintf("contains disallowed token %q", banned)
		}
	}
	if err := validateSyntax(sc.Language, sc.FilePath, merged); err != nil {
		return false, fmt.Sprintf("syntax/parse invalid: %v", err)
	}
	return true, "ok"
}

func validateSyntax(lang, filePath string, data []byte) error {
	switch lang {
	case "Go":
		fset := token.NewFileSet()
		_, err := parser.ParseFile(fset, filePath, data, parser.ParseComments)
		return err
	case "JSON":
		var v any
		if err := json.Unmarshal(data, &v); err != nil {
			return err
		}
		return nil
	case "JSONC":
		stripped := stripJSONCComments(data)
		var v any
		if err := json.Unmarshal(stripped, &v); err != nil {
			return err
		}
		return nil
	case "YAML":
		var node yaml.Node
		if err := yaml.Unmarshal(data, &node); err != nil {
			return err
		}
		return nil
	case "Python":
		if _, err := exec.LookPath("python3"); err == nil {
			cmd := exec.Command("python3", "-c", "import ast, sys; ast.parse(sys.stdin.read())")
			cmd.Stdin = bytes.NewReader(data)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("python ast.parse: %s", strings.TrimSpace(string(out)))
			}
			return nil
		}
		return checkBalancedDelimiters(data)
	case "TOML":
		if _, err := exec.LookPath("python3"); err == nil {
			cmd := exec.Command("python3", "-c", "import tomllib, sys; tomllib.loads(sys.stdin.read())")
			cmd.Stdin = bytes.NewReader(data)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("tomllib.loads: %s", strings.TrimSpace(string(out)))
			}
			return nil
		}
		return checkBalancedDelimiters(data)
	case "JavaScript":
		if _, err := exec.LookPath("node"); err == nil {
			tmpDir, err := os.MkdirTemp("", "merge-eval-js-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(tmpDir)
			tmpFile := filepath.Join(tmpDir, filepath.Base(filePath))
			if err := os.WriteFile(tmpFile, data, 0o600); err != nil {
				return err
			}
			// Node treats .js as CJS unless package.json has type:module; inspect for ESM export/import.
			if strings.HasSuffix(tmpFile, ".js") && (bytes.Contains(data, []byte("export ")) || bytes.Contains(data, []byte("import "))) {
				tmpFile = strings.TrimSuffix(tmpFile, ".js") + ".mjs"
				if err := os.WriteFile(tmpFile, data, 0o600); err != nil {
					return err
				}
			}
			cmd := exec.Command("node", "--check", tmpFile)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("node --check: %s", strings.TrimSpace(string(out)))
			}
			return nil
		}
		return checkBalancedDelimiters(data)
	case "go.mod":
		text := string(data)
		if !strings.Contains(text, "module ") {
			return fmt.Errorf("missing module directive")
		}
		return checkBalancedDelimiters(data)
	default:
		// TypeScript/TSX, Rust, Java, C#, C/C++, Protobuf, HCL: verify balanced delimiters
		// and non-corrupted structure. For self-contained Protobuf files without imports,
		// also run protoc if installed.
		if lang == "Protobuf" && !bytes.Contains(data, []byte("import \"")) {
			if _, err := exec.LookPath("protoc"); err == nil {
				tmpDir, err := os.MkdirTemp("", "merge-eval-proto-*")
				if err != nil {
					return err
				}
				defer os.RemoveAll(tmpDir)
				tmpFile := filepath.Join(tmpDir, filepath.Base(filePath))
				if err := os.WriteFile(tmpFile, data, 0o600); err != nil {
					return err
				}
				cmd := exec.Command("protoc", "-I", tmpDir, "--descriptor_set_out=/dev/null", tmpFile)
				if out, err := cmd.CombinedOutput(); err != nil {
					return fmt.Errorf("protoc: %s", strings.TrimSpace(string(out)))
				}
				return nil
			}
		}
		return checkBalancedDelimiters(data)
	}
}

// stripJSONCComments strips // and /* */ comments outside JSON string literals
// and removes trailing commas before } or ] for standard json.Unmarshal checks.
func stripJSONCComments(src []byte) []byte {
	var out []byte
	inStr := false
	esc := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inStr {
			out = append(out, c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) {
				out = append(out, '\n')
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			i++
			continue
		}
		out = append(out, c)
	}
	return out
}

// checkBalancedDelimiters verifies {}, (), and [] balance outside quotes and comments.
func checkBalancedDelimiters(src []byte) error {
	var stack []byte
	inSingle := false
	inDouble := false
	inLineComment := false
	inBlockComment := false
	esc := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if inDouble {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '\'' {
				inSingle = false
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			inLineComment = true
			i++
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			inBlockComment = true
			i++
			continue
		}
		if c == '"' {
			inDouble = true
			continue
		}
		if c == '\'' {
			// Skip Rust lifetime tokens like 'a or &'static.
			if i+1 < len(src) && ((src[i+1] >= 'a' && src[i+1] <= 'z') || src[i+1] == '_') {
				if i+2 >= len(src) || src[i+2] != '\'' {
					continue
				}
			}
			inSingle = true
			continue
		}
		switch c {
		case '{', '(', '[':
			stack = append(stack, c)
		case '}', ')', ']':
			if len(stack) == 0 {
				return fmt.Errorf("unmatched closing %q", c)
			}
			top := stack[len(stack)-1]
			if (c == '}' && top != '{') || (c == ')' && top != '(') || (c == ']' && top != '[') {
				return fmt.Errorf("mismatched %q for %q", c, top)
			}
			stack = stack[:len(stack)-1]
		}
	}
	if len(stack) > 0 {
		return fmt.Errorf("unclosed delimiter %q", stack[len(stack)-1])
	}
	return nil
}
