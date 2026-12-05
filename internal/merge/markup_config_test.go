package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// INI (.ini, .cfg) tests
// ===========================================================================

func TestTryAutoMergeINIAndCfg(t *testing.T) {
	base := `; Global settings
[server]
host = 127.0.0.1
port: 8080

[database]
driver = postgres
`
	ours := `; Global settings
[server]
host = 127.0.0.1
port: 8080
# Enable TLS
tls = true

[database]
driver = postgres

[cache]
backend = redis
`
	theirs := `; Global settings
[server]
host = 127.0.0.1
port: 8080
workers: 4

[database]
driver = postgres
pool_size = 20
`
	for _, p := range []string{"config/app.ini", "setup.cfg"} {
		got, ok := TryAutoMerge(p, []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("%s: expected clean INI merge", p)
		}
		out := string(got)
		for _, want := range []string{
			"; Global settings",
			"port: 8080",
			"workers: 4",
			"# Enable TLS\ntls = true",
			"pool_size = 20",
			"[cache]\nbackend = redis",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: missing %q in:\n%s", p, want, out)
			}
		}
		idem, ok := TryAutoMerge(p, []byte(ours), got, got)
		if !ok || string(idem) != out {
			t.Fatalf("%s: not idempotent", p)
		}
	}
}

func TestTryAutoMergeINIFailSafeCases(t *testing.T) {
	t.Run("same key conflicting values", func(t *testing.T) {
		base := "[server]\nport = 8080\n"
		ours := "[server]\nport = 8443\n"
		theirs := "[server]\nport = 9000\n"
		if got, ok := TryAutoMerge("app.ini", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same INI key, got:\n%s", got)
		}
	})

	t.Run("delete vs modify", func(t *testing.T) {
		base := "[server]\nhost = localhost\nport = 8080\n"
		ours := "[server]\nhost = localhost\n"
		theirs := "[server]\nhost = localhost\nport = 9090\n"
		if got, ok := TryAutoMerge("app.ini", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on delete vs modify, got:\n%s", got)
		}
	})

	t.Run("duplicate key in input fails safe", func(t *testing.T) {
		base := "[s]\na = 1\n"
		ours := "[s]\na = 1\na = 2\n"
		theirs := "[s]\na = 1\nb = 3\n"
		if _, ok := TryAutoMerge("app.ini", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on duplicate INI key")
		}
	})

	t.Run("invalid INI syntax fails safe", func(t *testing.T) {
		base := "[s]\na = 1\n"
		ours := "[unclosed\na = 1\n"
		theirs := "[s]\na = 1\nb = 2\n"
		if _, ok := TryAutoMerge("app.ini", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on invalid INI syntax")
		}
	})

	t.Run("ValidateMerged rejects distant duplicate INI keys", func(t *testing.T) {
		base := "[s]\na = 1\nb = 2\nc = 3\n"
		ours := "[s]\ndup = ours\na = 1\nb = 2\nc = 3\n"
		theirs := "[s]\na = 1\nb = 2\nc = 3\ndup = theirs\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		if reason, valid := ValidateMerged("app.ini", []byte(base), []byte(ours), []byte(theirs), merged); valid {
			t.Fatalf("expected ValidateMerged to reject duplicate INI key:\n%s", merged)
		} else if !strings.Contains(reason, "duplicate key") {
			t.Errorf("unexpected reason: %q", reason)
		}
	})
}

// ===========================================================================
// Java .properties tests
// ===========================================================================

func TestTryAutoMergeJavaProperties(t *testing.T) {
	base := `# Application settings
! Managed properties
app.name = demo
app.desc = First line \
    second line \
    third line
app.mode: prod
`
	ours := `# Application settings
! Managed properties
app.name = demo
app.desc = First line \
    second line \
    third line
app.mode: prod
# Added by ours
app.ours = true
`
	theirs := `# Application settings
! Managed properties
app.name = demo
app.desc = First line \
    second line \
    third line
app.mode: prod
app.theirs: 42
`
	got, ok := TryAutoMerge("src/main/resources/application.properties", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean .properties merge")
	}
	out := string(got)
	for _, want := range []string{
		"# Application settings",
		"! Managed properties",
		"app.desc = First line \\\n    second line \\\n    third line",
		"app.mode: prod",
		"# Added by ours\napp.ours = true",
		"app.theirs: 42",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	idem, ok := TryAutoMerge("application.properties", []byte(ours), got, got)
	if !ok || string(idem) != out {
		t.Fatal("properties merge not idempotent")
	}
}

func TestTryAutoMergeJavaPropertiesFailSafeCases(t *testing.T) {
	t.Run("same key value conflict", func(t *testing.T) {
		base := "db.pool = 10\n"
		ours := "db.pool = 20\n"
		theirs := "db.pool: 30\n"
		if got, ok := TryAutoMerge("app.properties", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same property key, got:\n%s", got)
		}
	})

	t.Run("escaped key collision conflict", func(t *testing.T) {
		base := "a = 1\n"
		ours := "a = 1\nfoo\\:bar = ours\n"
		theirs := "a = 1\nfoo\\:bar: theirs\n"
		if got, ok := TryAutoMerge("app.properties", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on escaped key collision, got:\n%s", got)
		}
	})

	t.Run("delete vs modify", func(t *testing.T) {
		base := "a = 1\nb = 2\n"
		ours := "a = 1\n"
		theirs := "a = 1\nb = 3\n"
		if _, ok := TryAutoMerge("app.properties", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected conflict on delete vs modify")
		}
	})

	t.Run("dangling backslash continuation fails safe", func(t *testing.T) {
		base := "a = 1\n"
		ours := "a = 1\nb = broken\\\n"
		theirs := "a = 1\nc = 3\n"
		if _, ok := TryAutoMerge("app.properties", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on dangling continuation")
		}
	})

	t.Run("ValidateMerged catches distant duplicate property keys", func(t *testing.T) {
		base := "a = 1\nb = 2\nc = 3\n"
		ours := "dup = 1\na = 1\nb = 2\nc = 3\n"
		theirs := "a = 1\nb = 2\nc = 3\ndup: 2\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		if reason, valid := ValidateMerged("app.properties", []byte(base), []byte(ours), []byte(theirs), merged); valid {
			t.Fatalf("expected ValidateMerged to reject duplicate property key:\n%s", merged)
		} else if !strings.Contains(reason, "duplicate key") {
			t.Errorf("unexpected reason: %q", reason)
		}
	})
}

// ===========================================================================
// XML / XHTML (.xml, .xhtml) tests
// ===========================================================================

func TestTryAutoMergeXMLMavenPomAndAttributes(t *testing.T) {
	base := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <dependencies>
    <dependency>
      <groupId>org.slf4j</groupId>
      <artifactId>slf4j-api</artifactId>
      <version>2.0.9</version>
    </dependency>
  </dependencies>
</project>
`
	ours := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0" oursAttr="yes">
  <modelVersion>4.0.0</modelVersion>
  <dependencies>
    <dependency>
      <groupId>org.slf4j</groupId>
      <artifactId>slf4j-api</artifactId>
      <version>2.0.9</version>
    </dependency>
    <dependency>
      <groupId>com.google.guava</groupId>
      <artifactId>guava</artifactId>
      <version>33.0.0-jre</version>
    </dependency>
  </dependencies>
</project>
`
	theirs := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0" theirsAttr="ok">
  <modelVersion>4.0.0</modelVersion>
  <dependencies>
    <dependency>
      <groupId>org.slf4j</groupId>
      <artifactId>slf4j-api</artifactId>
      <version>2.0.9</version>
    </dependency>
    <dependency>
      <groupId>org.junit.jupiter</groupId>
      <artifactId>junit-jupiter</artifactId>
      <version>5.10.2</version>
    </dependency>
  </dependencies>
</project>
`
	got, ok := TryAutoMerge("pom.xml", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean Maven pom.xml merge")
	}
	out := string(got)
	for _, want := range []string{
		`<?xml version="1.0" encoding="UTF-8"?>`,
		`xmlns="http://maven.apache.org/POM/4.0.0"`,
		`oursAttr="yes"`,
		`theirsAttr="ok"`,
		`<artifactId>slf4j-api</artifactId>`,
		`<artifactId>guava</artifactId>`,
		`<artifactId>junit-jupiter</artifactId>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	idem, ok := TryAutoMerge("pom.xml", []byte(ours), got, got)
	if !ok || string(idem) != out {
		t.Fatal("XML merge not idempotent")
	}
}

func TestTryAutoMergeXMLCsprojAndXHTML(t *testing.T) {
	base := `<Project Sdk="Microsoft.NET.Sdk">
  <ItemGroup>
    <PackageReference Include="Newtonsoft.Json" Version="13.0.3" />
  </ItemGroup>
</Project>
`
	ours := `<Project Sdk="Microsoft.NET.Sdk">
  <ItemGroup>
    <PackageReference Include="Newtonsoft.Json" Version="13.0.3" />
    <PackageReference Include="Serilog" Version="3.1.1" />
  </ItemGroup>
</Project>
`
	theirs := `<Project Sdk="Microsoft.NET.Sdk">
  <ItemGroup>
    <PackageReference Include="Newtonsoft.Json" Version="13.0.3" />
    <PackageReference Include="xunit" Version="2.7.0" />
  </ItemGroup>
</Project>
`
	// Test both .xml and .xhtml dispatch (using .xml for MSBuild-style PackageReference).
	got, ok := TryAutoMerge("packages.xml", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean PackageReference XML merge")
	}
	out := string(got)
	if !strings.Contains(out, `Include="Serilog"`) || !strings.Contains(out, `Include="xunit"`) {
		t.Fatalf("missing merged PackageReferences:\n%s", out)
	}

	// XHTML with unique id elements.
	xBase := `<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
  <head>
    <title>Doc</title>
  </head>
  <body>
    <div id="intro">Hello</div>
  </body>
</html>
`
	xOurs := `<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
  <head>
    <title>Doc</title>
  </head>
  <body>
    <div id="intro">Hello</div>
    <div id="ours">Ours section</div>
  </body>
</html>
`
	xTheirs := `<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
  <head>
    <title>Doc</title>
  </head>
  <body>
    <div id="intro">Hello</div>
    <div id="theirs">Theirs section</div>
  </body>
</html>
`
	xGot, ok := TryAutoMerge("page.xhtml", []byte(xBase), []byte(xOurs), []byte(xTheirs))
	if !ok {
		t.Fatal("expected clean XHTML merge")
	}
	if !strings.Contains(string(xGot), `id="ours"`) || !strings.Contains(string(xGot), `id="theirs"`) {
		t.Fatalf("missing merged XHTML divs:\n%s", xGot)
	}
}

func TestTryAutoMergeXMLFailSafeCases(t *testing.T) {
	t.Run("conflicting attribute value", func(t *testing.T) {
		base := `<cfg version="1"/>`
		ours := `<cfg version="2"/>`
		theirs := `<cfg version="3"/>`
		if got, ok := TryAutoMerge("cfg.xml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on attribute value, got:\n%s", got)
		}
	})

	t.Run("conflicting text content", func(t *testing.T) {
		base := `<cfg><name>a</name></cfg>`
		ours := `<cfg><name>b</name></cfg>`
		theirs := `<cfg><name>c</name></cfg>`
		if got, ok := TryAutoMerge("cfg.xml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on text content, got:\n%s", got)
		}
	})

	t.Run("duplicate unkeyed sibling elements fail safe", func(t *testing.T) {
		base := `<list><item>a</item><item>b</item></list>`
		ours := `<list><item>a</item><item>b</item><item>c</item></list>`
		theirs := `<list><item>a</item><item>b</item><item>d</item></list>`
		if got, ok := TryAutoMerge("list.xml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate unkeyed siblings, got:\n%s", got)
		}
	})

	t.Run("malformed XML fails safe and rejected by ValidateMerged", func(t *testing.T) {
		base := `<root><a id="1">ok</a></root>`
		ours := `<root><a id="1">ok</a><b id="2">unclosed</root>`
		theirs := `<root><a id="1">ok</a><c id="3">ok</c></root>`
		if _, ok := TryAutoMerge("bad.xml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on malformed XML")
		}
		if reason, valid := ValidateMerged("bad.xml", []byte(base), []byte(ours), []byte(theirs), []byte(ours)); valid {
			t.Fatal("expected ValidateMerged to reject malformed XML")
		} else if !strings.Contains(reason, "well-formed XML") {
			t.Errorf("unexpected reason: %q", reason)
		}
	})
}

// ===========================================================================
// HTML (.html, .htm) tests
// ===========================================================================

func TestTryAutoMergeHTMLHeadAndIDElements(t *testing.T) {
	base := `<!DOCTYPE html>
<html lang="en">
  <head>
    <meta charset="utf-8">
    <title>App</title>
    <link rel="stylesheet" href="/base.css">
  </head>
  <body>
    <main>
      <section id="hero">
        <h1>Welcome</h1>
        <hr>
        <img src="/logo.png" alt="Logo">
      </section>
    </main>
  </body>
</html>
`
	ours := `<!DOCTYPE html>
<html lang="en">
  <head>
    <meta charset="utf-8">
    <meta name="description" content="Demo app">
    <title>App</title>
    <link rel="stylesheet" href="/base.css">
    <link rel="stylesheet" href="/theme.css">
  </head>
  <body>
    <main>
      <section id="hero">
        <h1>Welcome</h1>
        <hr>
        <img src="/logo.png" alt="Logo">
      </section>
      <section id="features">
        <p>Fast merges</p>
      </section>
    </main>
  </body>
</html>
`
	theirs := `<!DOCTYPE html>
<html lang="en">
  <head>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <title>App</title>
    <link rel="stylesheet" href="/base.css">
    <script src="/app.js" defer></script>
  </head>
  <body>
    <main>
      <section id="hero">
        <h1>Welcome</h1>
        <hr>
        <img src="/logo.png" alt="Logo">
      </section>
      <section id="pricing">
        <p>Free tier</p>
      </section>
    </main>
  </body>
</html>
`
	for _, p := range []string{"index.html", "pages/home.htm"} {
		got, ok := TryAutoMerge(p, []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("%s: expected clean HTML merge", p)
		}
		out := string(got)
		for _, want := range []string{
			"<!DOCTYPE html>",
			`<meta charset="utf-8">`,
			`<meta name="description" content="Demo app">`,
			`<meta name="viewport" content="width=device-width, initial-scale=1">`,
			`<link rel="stylesheet" href="/theme.css">`,
			`<script src="/app.js" defer></script>`,
			`<section id="features">`,
			`<section id="pricing">`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: missing %q in:\n%s", p, want, out)
			}
		}
		idem, ok := TryAutoMerge(p, []byte(ours), got, got)
		if !ok || string(idem) != out {
			t.Fatalf("%s: HTML merge not idempotent", p)
		}
	}
}

func TestTryAutoMergeHTMLFailSafeCases(t *testing.T) {
	t.Run("ambiguous sibling order without ids fails safe", func(t *testing.T) {
		base := "<html><body><div>one</div></body></html>\n"
		ours := "<html><body><div>one</div><div>ours</div></body></html>\n"
		theirs := "<html><body><div>one</div><div>theirs</div></body></html>\n"
		if got, ok := TryAutoMerge("index.html", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on ambiguous sibling divs without ids, got:\n%s", got)
		}
	})

	t.Run("conflicting meta description in head", func(t *testing.T) {
		base := "<html><head><meta name=\"description\" content=\"base\"></head><body></body></html>\n"
		ours := "<html><head><meta name=\"description\" content=\"ours\"></head><body></body></html>\n"
		theirs := "<html><head><meta name=\"description\" content=\"theirs\"></head><body></body></html>\n"
		if got, ok := TryAutoMerge("index.html", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same meta name, got:\n%s", got)
		}
	})

	t.Run("malformed unclosed tag fails safe", func(t *testing.T) {
		base := "<html><body><div id=\"a\">ok</div></body></html>\n"
		ours := "<html><body><div id=\"a\">ok</span></body></html>\n"
		theirs := "<html><body><div id=\"a\">ok</div><div id=\"b\">hi</div></body></html>\n"
		if _, ok := TryAutoMerge("index.html", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on mismatched HTML tag")
		}
	})

	t.Run("ValidateMerged catches duplicate HTML id after line merge", func(t *testing.T) {
		base := "<html><body>\n<div id=\"a\">1</div>\n<div id=\"b\">2</div>\n<div id=\"c\">3</div>\n</body></html>\n"
		ours := "<html><body>\n<div id=\"dup\">ours</div>\n<div id=\"a\">1</div>\n<div id=\"b\">2</div>\n<div id=\"c\">3</div>\n</body></html>\n"
		theirs := "<html><body>\n<div id=\"a\">1</div>\n<div id=\"b\">2</div>\n<div id=\"c\">3</div>\n<div id=\"dup\">theirs</div>\n</body></html>\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		if reason, valid := ValidateMerged("index.html", []byte(base), []byte(ours), []byte(theirs), merged); valid {
			t.Fatalf("expected ValidateMerged to reject duplicate HTML id:\n%s", merged)
		} else if !strings.Contains(reason, "duplicate element id") {
			t.Errorf("unexpected reason: %q", reason)
		}
	})

	t.Run("ValidateMerged does not false-positive on HTML5 optional closing tag", func(t *testing.T) {
		base := "<html><body>\n<div id=\"a\">1</div>\n<div id=\"b\">2</div>\n<div id=\"c\">3</div>\n</body></html>\n"
		ours := "<html><body>\n<p>First paragraph\n<div id=\"a\">1</div>\n<div id=\"b\">2</div>\n<div id=\"c\">3</div>\n</body></html>\n"
		theirs := "<html><body>\n<div id=\"a\">1</div>\n<div id=\"b\">2</div>\n<div id=\"c\">3</div>\n<div id=\"d\">4</div>\n</body></html>\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		if reason, valid := ValidateMerged("index.html", []byte(base), []byte(ours), []byte(theirs), merged); !valid {
			t.Fatalf("ValidateMerged false-positived on valid HTML5 optional closing tag: %q", reason)
		}
	})
}

// ===========================================================================
// Markdown (.md) tests
// ===========================================================================

func TestTryAutoMergeMarkdownSectionsFrontmatterAndCodeFences(t *testing.T) {
	base := `---
title: Guide
version: 1
---
# Project Guide

Intro text.

## Usage

` + "```bash\n# This is a comment inside a fenced code block, NOT a heading\necho hello\n```\n" + `
## FAQ

Original FAQ answer.
`
	ours := `---
title: Guide
version: 1
author: alice
---
# Project Guide

Intro text.

## Usage

` + "```bash\n# This is a comment inside a fenced code block, NOT a heading\necho hello\n```\n" + `
## FAQ

Original FAQ answer.

## Architecture

Details added by ours.
`
	theirs := `---
title: Guide
version: 1
status: published
---
# Project Guide

Intro text.

## Usage

` + "```bash\n# This is a comment inside a fenced code block, NOT a heading\necho hello\n```\n" + `
## FAQ

Updated FAQ answer from theirs.

## Deployment

Details added by theirs.
`
	got, ok := TryAutoMerge("docs/guide.md", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean Markdown section-tree + frontmatter merge")
	}
	out := string(got)
	for _, want := range []string{
		"author: alice",
		"status: published",
		"# This is a comment inside a fenced code block, NOT a heading",
		"Updated FAQ answer from theirs.",
		"## Deployment\n\nDetails added by theirs.",
		"## Architecture\n\nDetails added by ours.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	idem, ok := TryAutoMerge("docs/guide.md", []byte(ours), got, got)
	if !ok || string(idem) != out {
		t.Fatal("Markdown merge not idempotent")
	}
}

func TestTryAutoMergeMarkdownTildeFenceAndNestedSubsections(t *testing.T) {
	base := `# API

## Endpoints

~~~python
# Not a heading
def ping():
    pass
~~~

### GET /health

Returns 200.
`
	ours := `# API

## Endpoints

~~~python
# Not a heading
def ping():
    pass
~~~

### GET /health

Returns 200.

### POST /items

Creates an item.
`
	theirs := `# API

## Endpoints

~~~python
# Not a heading
def ping():
    pass
~~~

### GET /health

Returns 200.

### DELETE /items

Deletes an item.
`
	got, ok := TryAutoMerge("API.md", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean nested Markdown subsection merge")
	}
	out := string(got)
	if !strings.Contains(out, "### POST /items") || !strings.Contains(out, "### DELETE /items") {
		t.Fatalf("missing merged subsections:\n%s", out)
	}
}

func TestTryAutoMergeMarkdownFailSafeCases(t *testing.T) {
	t.Run("overlapping edits inside same section conflict", func(t *testing.T) {
		base := "# Doc\n\n## Intro\n\nOriginal sentence.\n"
		ours := "# Doc\n\n## Intro\n\nOurs sentence.\n"
		theirs := "# Doc\n\n## Intro\n\nTheirs sentence.\n"
		if got, ok := TryAutoMerge("README.md", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on overlapping edits inside same section, got:\n%s", got)
		}
	})

	t.Run("conflicting YAML frontmatter key fails safe", func(t *testing.T) {
		base := "---\ntitle: Old\n---\n# Doc\n"
		ours := "---\ntitle: Ours\n---\n# Doc\n"
		theirs := "---\ntitle: Theirs\n---\n# Doc\n"
		if got, ok := TryAutoMerge("README.md", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on conflicting frontmatter key, got:\n%s", got)
		}
	})

	t.Run("both sides add same heading with different content fails safe", func(t *testing.T) {
		base := "# Doc\n\n## Intro\n\nHi.\n"
		ours := "# Doc\n\n## Intro\n\nHi.\n\n## Notes\n\nOurs notes.\n"
		theirs := "# Doc\n\n## Intro\n\nHi.\n\n## Notes\n\nTheirs notes.\n"
		if got, ok := TryAutoMerge("README.md", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict when both add same heading differently, got:\n%s", got)
		}
	})

	t.Run("unclosed fenced code block rejected by ValidateMerged", func(t *testing.T) {
		base := "# Doc\n\n```go\nfmt.Println(1)\n```\n"
		ours := "# Doc\n\n```go\nfmt.Println(1)\n"
		theirs := "# Doc\n\n```go\nfmt.Println(2)\n```\n"
		if reason, valid := ValidateMerged("README.md", []byte(base), []byte(ours), []byte(theirs), []byte(ours)); valid {
			t.Fatal("expected ValidateMerged to reject unclosed fenced code block")
		} else if !strings.Contains(reason, "unclosed fenced code block") {
			t.Errorf("unexpected reason: %q", reason)
		}
	})
}
