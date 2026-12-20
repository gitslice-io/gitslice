package automationspec

import (
	"reflect"
	"strings"
	"testing"
)

func TestBashAndDefaultsExcludeParsing(t *testing.T) {
	cfg := []byte(`version: 1
defaults:
  checkout: folder
  exclude:
    - turbo/packages/db/src/migrations/meta
    - ./tmp/
automations:
  inherit-excl:
    on: [changeset.created]
    action:
      bash:
        runs_on: [ci]
        image: node:22
        run: echo ok
  override-excl:
    on: [changeset.created]
    action:
      bash:
        runs_on: [ci]
        image: node:22
        exclude:
          - android
          - ios
        run: echo ok
  no-checkout:
    on: [changeset.created]
    action:
      bash:
        runs_on: [ci]
        image: node:22
        checkout: none
        run: echo ok
`)
	file, present, err := ParseConfig(cfg)
	if err != nil || !present {
		t.Fatalf("ParseConfig() = (%+v, %v, %v)", file, present, err)
	}
	wantDefault := []string{"turbo/packages/db/src/migrations/meta", "tmp"}
	if !reflect.DeepEqual(file.Defaults.Exclude, wantDefault) {
		t.Fatalf("defaults.Exclude = %v, want %v", file.Defaults.Exclude, wantDefault)
	}
	if got := file.Automations["inherit-excl"].Action.Bash.Exclude; !reflect.DeepEqual(got, wantDefault) {
		t.Fatalf("inherit-excl.Exclude = %v, want %v", got, wantDefault)
	}
	if got := file.Automations["override-excl"].Action.Bash.Exclude; !reflect.DeepEqual(got, []string{"android", "ios"}) {
		t.Fatalf("override-excl.Exclude = %v, want [android ios]", got)
	}
	if got := file.Automations["no-checkout"].Action.Bash.Exclude; len(got) != 0 {
		t.Fatalf("no-checkout.Exclude = %v, want empty when checkout: none", got)
	}

	// checkout: none combined with explicit exclude must fail.
	_, _, err = ParseConfig([]byte(`version: 1
automations:
  bad:
    on: [manual]
    action:
      bash:
        checkout: none
        exclude: [big]
        run: echo hi
`))
	if err == nil || !strings.Contains(err.Error(), "cannot be used with checkout: none") {
		t.Fatalf("checkout: none + exclude error = %v, want rejection", err)
	}

	// Path traversal in exclude must fail.
	_, _, err = ParseConfig([]byte(`version: 1
automations:
  bad:
    on: [manual]
    action:
      bash:
        checkout: folder
        exclude: [../secret]
        run: echo hi
`))
	if err == nil || !strings.Contains(err.Error(), "must not contain ..") {
		t.Fatalf("exclude traversal error = %v, want rejection", err)
	}

	// Glob patterns in exclude are accepted; invalid glob syntax is rejected.
	globFile, _, err := ParseConfig([]byte(`version: 1
automations:
  glob-ok:
    on: [manual]
    action:
      bash:
        checkout: folder
        exclude:
          - packages/db/src/migrations/meta/*_snapshot.json
          - "**/*.snap"
        run: echo hi
`))
	if err != nil {
		t.Fatalf("valid glob exclude rejected: %v", err)
	}
	wantGlobs := []string{"packages/db/src/migrations/meta/*_snapshot.json", "**/*.snap"}
	if got := globFile.Automations["glob-ok"].Action.Bash.Exclude; !reflect.DeepEqual(got, wantGlobs) {
		t.Fatalf("glob-ok.Exclude = %v, want %v", got, wantGlobs)
	}
	_, _, err = ParseConfig([]byte(`version: 1
automations:
  glob-bad:
    on: [manual]
    action:
      bash:
        checkout: folder
        exclude: ["[unclosed"]
        run: echo hi
`))
	if err == nil || !strings.Contains(err.Error(), "invalid glob pattern") {
		t.Fatalf("malformed glob exclude error = %v, want rejection", err)
	}
}

func TestParseSplitPartialWithBaseInheritsDefaultsAndServices(t *testing.T) {
	baseCfg, present, err := ParseConfig([]byte(`version: 1
defaults:
  runs_on: [ci]
  image: ghcr.io/acme/toolchain:1
  checkout: folder
  exclude: [big/snapshots]
  network: true
services:
  postgres:
    image: postgres:16
    env:
      POSTGRES_PASSWORD: test
`))
	if err != nil || !present || baseCfg == nil {
		t.Fatalf("ParseConfig(base) = (%+v, %v, %v)", baseCfg, present, err)
	}

	splitYAML := []byte(`version: 1
automations:
  test-db:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        services: [postgres]
        run: echo testing
`)
	splitFile, probs, err := ParseSplitPartialWithBase("db", splitYAML, baseCfg)
	if err != nil || len(probs) > 0 {
		t.Fatalf("ParseSplitPartialWithBase() = (%+v, %+v, %v)", splitFile, probs, err)
	}
	auto, ok := splitFile.Automations["test-db"]
	if !ok || auto.Action.Bash == nil {
		t.Fatalf("missing test-db bash automation: %+v", splitFile)
	}
	bash := auto.Action.Bash
	if bash.Image != "ghcr.io/acme/toolchain:1" {
		t.Fatalf("inherited image = %q, want ghcr.io/acme/toolchain:1", bash.Image)
	}
	if !reflect.DeepEqual(bash.RunsOn, []string{"ci"}) {
		t.Fatalf("inherited runs_on = %v, want [ci]", bash.RunsOn)
	}
	if !reflect.DeepEqual(bash.Exclude, []string{"big/snapshots"}) {
		t.Fatalf("inherited exclude = %v, want [big/snapshots]", bash.Exclude)
	}
	if !bash.ContainerNetwork {
		t.Fatal("expected inherited container network = true")
	}
	if svc, ok := bash.ServiceSpecs["postgres"]; !ok || svc.Image != "postgres:16" {
		t.Fatalf("inherited service postgres = %+v, want postgres:16", bash.ServiceSpecs)
	}
}
