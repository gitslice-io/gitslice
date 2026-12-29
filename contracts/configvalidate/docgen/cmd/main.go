package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"gitslice.io/gitslice/contracts/configvalidate/docgen"
)

func main() {
	protoDir := flag.String("proto-dir", "proto/config/v2", "directory containing v2 config .proto files")
	outPath := flag.String("out", "web/src/routes/doc/configReferenceData.generated.ts", "output TypeScript file path")
	flag.Parse()

	content, err := docgen.GenerateTypeScript(*protoDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen-config-docs: %v\n", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "gen-config-docs: mkdir %s: %v\n", filepath.Dir(*outPath), err)
		os.Exit(1)
	}
	if err := os.WriteFile(*outPath, content, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "gen-config-docs: write %s: %v\n", *outPath, err)
		os.Exit(1)
	}
}
