package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func assertBraceAutoMergeOK(t *testing.T, path, base, ours, theirs string, mustContain ...string) string {
	t.Helper()
	merged, ok := TryAutoMerge(path, []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatalf("%s: expected TryAutoMerge to succeed, got false", path)
	}
	out := string(merged)
	for _, want := range mustContain {
		if !strings.Contains(out, want) {
			t.Errorf("%s: merged output missing %q\n--- merged ---\n%s", path, want, out)
		}
	}
	if reason, valid := ValidateMerged(path, []byte(base), []byte(ours), []byte(theirs), merged); !valid {
		t.Errorf("%s: ValidateMerged rejected auto-merged output: %s\n--- merged ---\n%s", path, reason, out)
	}
	// Verify idempotence: re-merging identical merged sides must succeed cleanly.
	if again, ok2 := TryAutoMerge(path, []byte(base), merged, merged); !ok2 {
		t.Errorf("%s: TryAutoMerge was not idempotent on merged output\n--- merged ---\n%s", path, out)
	} else if normalizeSystemsSrc(string(again)) != normalizeSystemsSrc(out) {
		t.Errorf("%s: idempotent re-merge drifted\n--- first ---\n%s\n--- second ---\n%s", path, out, string(again))
	}
	return out
}

func assertBraceAutoMergeFail(t *testing.T, path, base, ours, theirs, why string) {
	t.Helper()
	if merged, ok := TryAutoMerge(path, []byte(base), []byte(ours), []byte(theirs)); ok {
		t.Fatalf("%s: expected TryAutoMerge to fail safe (%s), got:\n%s", path, why, string(merged))
	}
}

// ---------------------------------------------------------------------------
// 1. Kotlin (.kt, .kts)
// ---------------------------------------------------------------------------

func TestBraceMergeKotlin(t *testing.T) {
	base := `package com.acme.app

import kotlin.math.abs

class Greeter(private val prefix: String) {
    val defaultName: String = "world"

    fun greet(name: String): String {
        return "$prefix, $name!"
    }
}

fun helperBase(): Int = 1
`
	ours := `package com.acme.app

import kotlin.math.abs
import kotlin.math.max

class Greeter(private val prefix: String) {
    val defaultName: String = "world"

    fun greet(name: String): String {
        return "$prefix, $name!"
    }

    fun greet(count: Int): String {
        return "$prefix x$count"
    }
}

fun helperBase(): Int = 1

data class User(val id: Long)
`
	theirs := `package com.acme.app

import kotlin.math.abs
import kotlin.math.min

class Greeter(private val prefix: String) {
    val defaultName: String = "world"
    val version: Int = 2

    fun greet(name: String): String {
        return "$prefix, $name!"
    }
}

fun helperBase(): Int = 1

typealias UserId = Long
`
	assertBraceAutoMergeOK(t, "src/Greeter.kt", base, ours, theirs,
		"package com.acme.app",
		"import kotlin.math.max",
		"import kotlin.math.min",
		"fun greet(count: Int)",
		"val version: Int = 2",
		"data class User(val id: Long)",
		"typealias UserId = Long",
	)

	// .kts script extension support
	assertBraceAutoMergeOK(t, "scripts/build.kts",
		"import java.io.File\n\nval a = 1\n",
		"import java.io.File\nimport java.nio.file.Path\n\nval a = 1\nval b = 2\n",
		"import java.io.File\nimport java.net.URI\n\nval a = 1\nval c = 3\n",
		"import java.nio.file.Path", "import java.net.URI", "val b = 2", "val c = 3",
	)

	// Negative: duplicate same-signature overloaded fun
	oursDup := strings.Replace(base, "fun helperBase(): Int = 1", "fun helperBase(): Int = 1\n\nfun calc(x: Int): Int = x + 1", 1)
	theirsDup := strings.Replace(base, "fun helperBase(): Int = 1", "fun helperBase(): Int = 1\n\nfun calc(y: Int): Int = y + 2", 1)
	assertBraceAutoMergeFail(t, "src/Greeter.kt", base, oursDup, theirsDup, "duplicate same-signature fun")

	// Negative: same-member body conflict
	oursBody := strings.Replace(base, `"$prefix, $name!"`, `"$prefix: $name"`, 1)
	theirsBody := strings.Replace(base, `"$prefix, $name!"`, `"$prefix -> $name"`, 1)
	assertBraceAutoMergeFail(t, "src/Greeter.kt", base, oursBody, theirsBody, "same-member body conflict")

	// Negative: broken syntax (unbalanced brace)
	assertBraceAutoMergeFail(t, "src/Greeter.kt", base, ours+"\nfun broken() {\n", theirs, "unbalanced brace")

	// Negative: import local-name collision
	oursImpCol := strings.Replace(base, "import kotlin.math.abs", "import kotlin.math.abs\nimport com.a.Result", 1)
	theirsImpCol := strings.Replace(base, "import kotlin.math.abs", "import kotlin.math.abs\nimport com.b.Result", 1)
	assertBraceAutoMergeFail(t, "src/Greeter.kt", base, oursImpCol, theirsImpCol, "import local-name collision")

	// Negative: conflicting package header
	oursPkg := strings.Replace(base, "package com.acme.app", "package com.acme.v1", 1)
	theirsPkg := strings.Replace(base, "package com.acme.app", "package com.acme.v2", 1)
	assertBraceAutoMergeFail(t, "src/Greeter.kt", base, oursPkg, theirsPkg, "conflicting package")
}

// ---------------------------------------------------------------------------
// 2. Swift (.swift)
// ---------------------------------------------------------------------------

func TestBraceMergeSwift(t *testing.T) {
	base := `import Foundation

actor Cache {
    var items: [String: String] = [:]

    func get(_ key: String) -> String? {
        return items[key]
    }
}

func baseHelper() -> Int {
    return 0
}
`
	ours := `import Foundation
@testable import CoreKit

actor Cache {
    var items: [String: String] = [:]

    func get(_ key: String) -> String? {
        return items[key]
    }

    func set(_ key: String, value: String) {
        items[key] = value
    }
}

func baseHelper() -> Int {
    return 0
}

struct Entry {
    let key: String
}
`
	theirs := `import Foundation
import OSLog

actor Cache {
    var items: [String: String] = [:]

    func get(_ key: String) -> String? {
        return items[key]
    }

    func get(index i: Int) -> String? {
        return nil
    }
}

func baseHelper() -> Int {
    return 0
}

typealias CacheKey = String
`
	assertBraceAutoMergeOK(t, "Sources/Cache.swift", base, ours, theirs,
		"@testable import CoreKit",
		"import OSLog",
		"func set(_ key: String, value: String)",
		"func get(index i: Int)",
		"struct Entry",
		"typealias CacheKey = String",
	)

	// Negative: #if preprocessor hazard MUST fail safe
	oursPreproc := "#if DEBUG\n" + ours + "#endif\n"
	assertBraceAutoMergeFail(t, "Sources/Cache.swift", base, oursPreproc, theirs, "#if preprocessor hazard")

	// Negative: duplicate symbol
	oursDup := base + "\nstruct Entry { let a: Int }\n"
	theirsDup := base + "\nstruct Entry { let b: Int }\n"
	assertBraceAutoMergeFail(t, "Sources/Cache.swift", base, oursDup, theirsDup, "duplicate struct")

	// Negative: same-member body conflict
	oursBody := strings.Replace(base, "return items[key]", "return items[key]?.trimmingCharacters(in: .whitespaces)", 1)
	theirsBody := strings.Replace(base, "return items[key]", "return items[key] ?? \"\"", 1)
	assertBraceAutoMergeFail(t, "Sources/Cache.swift", base, oursBody, theirsBody, "same-member body conflict")

	// Negative: broken syntax (unterminated extended string)
	assertBraceAutoMergeFail(t, "Sources/Cache.swift", base, ours+"\nlet bad = #\"unterminated\n", theirs, "unterminated extended string")
}

// ---------------------------------------------------------------------------
// 3. Dart (.dart)
// ---------------------------------------------------------------------------

func TestBraceMergeDart(t *testing.T) {
	base := `library acme.client;

import 'dart:async';

class Client {
  final String host;

  Client(this.host);

  Future<void> connect() async {
    print(host);
  }
}

String baseUrl() => 'https://example.com';
`
	ours := `library acme.client;

import 'dart:async';
import 'dart:convert';
export 'src/models.dart';

class Client {
  final String host;

  Client(this.host);

  Client.local() : host = 'localhost';

  Future<void> connect() async {
    print(host);
  }

  Future<void> close() async {}
}

String baseUrl() => 'https://example.com';

mixin Logger {
  void log(String msg) => print(msg);
}
`
	theirs := `library acme.client;

import 'dart:async';
import 'dart:io';
part 'client_ext.dart';

class Client {
  final String host;
  final int port = 443;

  Client(this.host);

  Future<void> connect() async {
    print(host);
  }

  String get endpoint => 'https://$host';
}

String baseUrl() => 'https://example.com';

typedef JsonMap = Map<String, dynamic>;
`
	assertBraceAutoMergeOK(t, "lib/client.dart", base, ours, theirs,
		"library acme.client;",
		"import 'dart:convert';",
		"import 'dart:io';",
		"export 'src/models.dart';",
		"part 'client_ext.dart';",
		"Client.local()",
		"final int port = 443;",
		"Future<void> close()",
		"String get endpoint",
		"mixin Logger",
		"typedef JsonMap",
	)

	// Negative: duplicate method (Dart has no overloading)
	oursDup := strings.Replace(base, "Future<void> connect() async {\n    print(host);\n  }", "Future<void> connect() async {\n    print(host);\n  }\n\n  void ping() {}", 1)
	theirsDup := strings.Replace(base, "Future<void> connect() async {\n    print(host);\n  }", "Future<void> connect() async {\n    print(host);\n  }\n\n  void ping(int n) {}", 1)
	assertBraceAutoMergeFail(t, "lib/client.dart", base, oursDup, theirsDup, "duplicate Dart method")

	// Negative: same-body conflict
	oursBody := strings.Replace(base, "print(host);", "print('connect $host');", 1)
	theirsBody := strings.Replace(base, "print(host);", "print('dial $host');", 1)
	assertBraceAutoMergeFail(t, "lib/client.dart", base, oursBody, theirsBody, "same-member body conflict")

	// Negative: broken syntax
	assertBraceAutoMergeFail(t, "lib/client.dart", base, ours+"\nvoid bad() {\n", theirs, "unbalanced brace")

	// Negative: conflicting import alias
	oursAlias := strings.Replace(base, "import 'dart:async';", "import 'dart:async';\nimport 'a.dart' as http;", 1)
	theirsAlias := strings.Replace(base, "import 'dart:async';", "import 'dart:async';\nimport 'b.dart' as http;", 1)
	assertBraceAutoMergeFail(t, "lib/client.dart", base, oursAlias, theirsAlias, "conflicting import alias")
}

// ---------------------------------------------------------------------------
// 4. Scala (.scala, .sbt)
// ---------------------------------------------------------------------------

func TestBraceMergeScala(t *testing.T) {
	base := `package com.acme.core

import scala.collection.mutable.{ArrayBuffer}

class Engine {
  def start(): Unit = {
    println("start")
  }
}

object Engine {
  val defaultPort: Int = 8080
}
`
	ours := `package com.acme.core

import scala.collection.mutable.{ArrayBuffer, ListBuffer}
import scala.concurrent.Future

class Engine {
  def start(): Unit = {
    println("start")
  }

  def stop(): Unit = {
    println("stop")
  }
}

object Engine {
  val defaultPort: Int = 8080
  def create(): Engine = new Engine()
}

case class Config(host: String)
`
	theirs := `package com.acme.core

import scala.collection.mutable.{ArrayBuffer, Map}
import scala.util.Try

class Engine {
  def start(): Unit = {
    println("start")
  }

  def start(port: Int): Unit = {
    println(port)
  }
}

object Engine {
  val defaultPort: Int = 8080
  val maxRetries: Int = 3
}

trait HealthCheck {
  def healthy: Boolean
}
`
	assertBraceAutoMergeOK(t, "src/Engine.scala", base, ours, theirs,
		"import scala.collection.mutable.{ArrayBuffer, ListBuffer, Map}",
		"import scala.concurrent.Future",
		"import scala.util.Try",
		"def stop(): Unit",
		"def start(port: Int): Unit",
		"def create(): Engine",
		"val maxRetries: Int = 3",
		"case class Config(host: String)",
		"trait HealthCheck",
	)

	// .sbt extension support
	assertBraceAutoMergeOK(t, "build.sbt",
		"import sbt._\n\nval scalaV = \"2.13.14\"\n",
		"import sbt._\nimport sbt.Keys._\n\nval scalaV = \"2.13.14\"\nlazy val core = project\n",
		"import sbt._\nimport java.io.File\n\nval scalaV = \"2.13.14\"\nlazy val cli = project\n",
		"lazy val core = project", "lazy val cli = project",
	)

	// Negative: duplicate same-signature def
	oursDup := base + "\ndef run(x: Int): Int = x + 1\n"
	theirsDup := base + "\ndef run(y: Int): Int = y + 2\n"
	assertBraceAutoMergeFail(t, "src/Engine.scala", base, oursDup, theirsDup, "duplicate def")

	// Negative: same-body conflict
	oursBody := strings.Replace(base, `println("start")`, `println("boot")`, 1)
	theirsBody := strings.Replace(base, `println("start")`, `println("init")`, 1)
	assertBraceAutoMergeFail(t, "src/Engine.scala", base, oursBody, theirsBody, "same-member body conflict")

	// Negative: broken syntax
	assertBraceAutoMergeFail(t, "src/Engine.scala", base, ours+"\nclass Broken {\n", theirs, "unbalanced brace")

	// Negative: wildcard import hazard
	oursWild := strings.Replace(base, "import scala.collection.mutable.{ArrayBuffer}", "import scala.collection.mutable.{ArrayBuffer}\nimport scala.util._", 1)
	theirsWild := strings.Replace(base, "import scala.collection.mutable.{ArrayBuffer}", "import scala.collection.mutable.{ArrayBuffer}\nimport scala.util.Try", 1)
	assertBraceAutoMergeFail(t, "src/Engine.scala", base, oursWild, theirsWild, "wildcard import overlap")
}

// ---------------------------------------------------------------------------
// 5. PHP (.php, .phtml, .php3-.php5, .phps, .phpt)
// ---------------------------------------------------------------------------

func TestBraceMergePHP(t *testing.T) {
	base := `<?php

declare(strict_types=1);

namespace Acme\Service;

use Psr\Log\LoggerInterface;

class UserService
{
    private string $table = 'users';

    public function find(int $id): ?array
    {
        return null;
    }
}

function baseHelper(): int
{
    return 1;
}
`
	ours := `<?php

declare(strict_types=1);

namespace Acme\Service;

use Psr\Log\LoggerInterface;
use Acme\Repo\UserRepo;

class UserService
{
    private string $table = 'users';

    public function find(int $id): ?array
    {
        return null;
    }

    public function create(array $data): int
    {
        return 42;
    }
}

function baseHelper(): int
{
    return 1;
}

trait Auditable
{
    public function touch(): void {}
}
`
	theirs := `<?php

declare(strict_types=1);

namespace Acme\Service;

use Psr\Log\LoggerInterface;
use Acme\Event\UserCreated;

class UserService
{
    private string $table = 'users';
    public const VERSION = '1.0';

    public function find(int $id): ?array
    {
        return null;
    }

    public function delete(int $id): bool
    {
        return true;
    }
}

function baseHelper(): int
{
    return 1;
}

enum Role: string
{
    case Admin = 'admin';
}
`
	for _, ext := range []string{".php", ".phtml", ".php3", ".php4", ".php5", ".phps", ".phpt"} {
		assertBraceAutoMergeOK(t, "src/UserService"+ext, base, ours, theirs,
			"<?php",
			"declare(strict_types=1);",
			"namespace Acme\\Service;",
			"use Acme\\Repo\\UserRepo;",
			"use Acme\\Event\\UserCreated;",
			"public const VERSION = '1.0';",
			"public function create(array $data): int",
			"public function delete(int $id): bool",
			"trait Auditable",
			"enum Role: string",
		)
	}

	// Negative: mixed HTML/PHP template MUST fail safe!
	mixedBase := "<html><body><?php echo $a; ?></body></html>\n"
	mixedOurs := "<html><body><?php echo $a; echo $b; ?></body></html>\n"
	mixedTheirs := "<html><body><?php echo $a; echo $c; ?></body></html>\n"
	assertBraceAutoMergeFail(t, "views/index.phtml", mixedBase, mixedOurs, mixedTheirs, "mixed HTML/PHP template")

	// Negative: trailing HTML after ?> MUST fail safe!
	assertBraceAutoMergeFail(t, "views/page.php", base, ours+"\n?>\n<div>html</div>\n", theirs, "trailing HTML after ?>")

	// Negative: PHP case-insensitive duplicate method collision (`save()` vs `SAVE()`)
	oursCaseDup := strings.Replace(base, "return null;\n    }", "return null;\n    }\n\n    public function save(): void {}", 1)
	theirsCaseDup := strings.Replace(base, "return null;\n    }", "return null;\n    }\n\n    public function SAVE(): void {}", 1)
	assertBraceAutoMergeFail(t, "src/UserService.php", base, oursCaseDup, theirsCaseDup, "case-insensitive PHP method collision")

	// Negative: same-body conflict
	oursBody := strings.Replace(base, "return null;", "return [];", 1)
	theirsBody := strings.Replace(base, "return null;", "return ['id' => $id];", 1)
	assertBraceAutoMergeFail(t, "src/UserService.php", base, oursBody, theirsBody, "same-member body conflict")

	// Negative: broken syntax
	assertBraceAutoMergeFail(t, "src/UserService.php", base, ours+"\nfunction broken() {\n", theirs, "unbalanced brace")
}

// ---------------------------------------------------------------------------
// 6. Solidity (.sol)
// ---------------------------------------------------------------------------

func TestBraceMergeSolidity(t *testing.T) {
	base := `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import {IERC20} from "./IERC20.sol";

contract Vault {
    address public owner;

    event Deposited(address indexed user, uint256 amount);

    function deposit(uint256 amount) external {
        require(amount > 0);
    }
}
`
	ours := `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import {IERC20, IERC20Metadata} from "./IERC20.sol";
import "./Ownable.sol";

contract Vault {
    address public owner;
    uint256 public totalDeposited;

    event Deposited(address indexed user, uint256 amount);

    function deposit(uint256 amount) external {
        require(amount > 0);
    }

    function withdraw(uint256 amount) external {
        require(amount > 0);
    }
}

interface IVault {
    function deposit(uint256 amount) external;
}
`
	theirs := `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import {IERC20, SafeERC20} from "./IERC20.sol";
import "./Pausable.sol";

contract Vault {
    address public owner;

    event Deposited(address indexed user, uint256 amount);
    error ZeroAmount();

    function deposit(uint256 amount) external {
        require(amount > 0);
    }

    function deposit(address token, uint256 amount) external {
        require(amount > 0);
    }
}

library VaultMath {
    function add(uint256 a, uint256 b) internal pure returns (uint256) {
        return a + b;
    }
}
`
	assertBraceAutoMergeOK(t, "contracts/Vault.sol", base, ours, theirs,
		"// SPDX-License-Identifier: MIT",
		"pragma solidity ^0.8.20;",
		`import {IERC20, IERC20Metadata, SafeERC20} from "./IERC20.sol";`,
		`import "./Ownable.sol";`,
		`import "./Pausable.sol";`,
		"uint256 public totalDeposited;",
		"error ZeroAmount();",
		"function withdraw(uint256 amount)",
		"function deposit(address token, uint256 amount)",
		"interface IVault",
		"library VaultMath",
	)

	// Negative: conflicting pragma solidity MUST fail safe!
	oursPragma := strings.Replace(base, "pragma solidity ^0.8.20;", "pragma solidity ^0.8.24;", 1)
	theirsPragma := strings.Replace(base, "pragma solidity ^0.8.20;", "pragma solidity ^0.8.26;", 1)
	assertBraceAutoMergeFail(t, "contracts/Vault.sol", base, oursPragma, theirsPragma, "conflicting pragma solidity")

	// Negative: conflicting SPDX license header MUST fail safe!
	oursSPDX := strings.Replace(base, "MIT", "Apache-2.0", 1)
	theirsSPDX := strings.Replace(base, "MIT", "GPL-3.0", 1)
	assertBraceAutoMergeFail(t, "contracts/Vault.sol", base, oursSPDX, theirsSPDX, "conflicting SPDX")

	// Negative: duplicate state variable
	oursDup := strings.Replace(base, "address public owner;", "address public owner;\n    uint256 public fee = 1;", 1)
	theirsDup := strings.Replace(base, "address public owner;", "address public owner;\n    uint256 public fee = 2;", 1)
	assertBraceAutoMergeFail(t, "contracts/Vault.sol", base, oursDup, theirsDup, "duplicate state var")

	// Negative: same-body conflict
	oursBody := strings.Replace(base, "require(amount > 0);", "require(amount > 1);", 1)
	theirsBody := strings.Replace(base, "require(amount > 0);", "require(amount >= 10);", 1)
	assertBraceAutoMergeFail(t, "contracts/Vault.sol", base, oursBody, theirsBody, "same-member body conflict")

	// Negative: broken syntax
	assertBraceAutoMergeFail(t, "contracts/Vault.sol", base, ours+"\ncontract Broken {\n", theirs, "unbalanced brace")
}

// ---------------------------------------------------------------------------
// 7. Gleam (.gleam)
// ---------------------------------------------------------------------------

func TestBraceMergeGleam(t *testing.T) {
	base := `//// Core math utilities.

import gleam/int
import gleam/option.{type Option}

pub const zero = 0

pub fn identity(x: Int) -> Int {
  x
}
`
	ours := `//// Core math utilities.

import gleam/int
import gleam/list
import gleam/option.{type Option, Some}

pub const zero = 0

pub fn identity(x: Int) -> Int {
  x
}

pub fn double(x: Int) -> Int {
  x * 2
}

pub type Sign {
  Positive
  Negative
}
`
	theirs := `//// Core math utilities.

import gleam/int
import gleam/option.{type Option, None}
import gleam/string

pub const zero = 0

pub fn identity(x: Int) -> Int {
  x
}

pub const max_value = 100

@external(erlang, "math", "pi")
pub fn pi() -> Float
`
	assertBraceAutoMergeOK(t, "src/math.gleam", base, ours, theirs,
		"import gleam/list",
		"import gleam/string",
		"import gleam/option.{None, Some, type Option}",
		"pub fn double(x: Int) -> Int",
		"pub type Sign",
		"pub const max_value = 100",
		"pub fn pi() -> Float",
	)

	// Negative: duplicate function
	oursDup := base + "\npub fn add(a: Int) -> Int { a + 1 }\n"
	theirsDup := base + "\npub fn add(a: Int) -> Int { a + 2 }\n"
	assertBraceAutoMergeFail(t, "src/math.gleam", base, oursDup, theirsDup, "duplicate gleam fn")

	// Negative: same-body conflict
	oursBody := strings.Replace(base, "  x\n", "  x + 1\n", 1)
	theirsBody := strings.Replace(base, "  x\n", "  x + 2\n", 1)
	assertBraceAutoMergeFail(t, "src/math.gleam", base, oursBody, theirsBody, "same-body conflict")

	// Negative: conflicting module import local name (`import a/foo` vs `import b/foo`)
	oursImpCol := strings.Replace(base, "import gleam/int", "import gleam/int\nimport a/util", 1)
	theirsImpCol := strings.Replace(base, "import gleam/int", "import gleam/int\nimport b/util", 1)
	assertBraceAutoMergeFail(t, "src/math.gleam", base, oursImpCol, theirsImpCol, "gleam module name collision")

	// Negative: broken syntax
	assertBraceAutoMergeFail(t, "src/math.gleam", base, ours+"\npub fn bad() {\n", theirs, "unbalanced brace")
}

// ---------------------------------------------------------------------------
// 8. QML (.qml)
// ---------------------------------------------------------------------------

func TestBraceMergeQML(t *testing.T) {
	base := `import QtQuick 2.15

Item {
    id: root
    width: 640

    property string title: "App"

    Button {
        id: okBtn
        text: "OK"
    }
}
`
	ours := `import QtQuick 2.15
import QtQuick.Controls 2.15

Item {
    id: root
    width: 640
    height: 480

    property string title: "App"
    signal accepted()

    Button {
        id: okBtn
        text: "OK"
        enabled: true
    }

    Button {
        id: cancelBtn
        text: "Cancel"
    }
}
`
	theirs := `import QtQuick 2.15
import QtQuick.Layouts 1.15

Item {
    id: root
    width: 640

    property string title: "App"
    property int count: 0

    function reset() {
        count = 0
    }

    Button {
        id: okBtn
        text: "OK"
        visible: true
    }
}
`
	assertBraceAutoMergeOK(t, "ui/Main.qml", base, ours, theirs,
		"import QtQuick.Controls 2.15",
		"import QtQuick.Layouts 1.15",
		"height: 480",
		"signal accepted()",
		"property int count: 0",
		"function reset()",
		"enabled: true",
		"visible: true",
		"id: cancelBtn",
	)

	// Negative: duplicate property
	oursDup := strings.Replace(base, `property string title: "App"`, "property string title: \"App\"\n    property int zoom: 1", 1)
	theirsDup := strings.Replace(base, `property string title: "App"`, "property string title: \"App\"\n    property int zoom: 2", 1)
	assertBraceAutoMergeFail(t, "ui/Main.qml", base, oursDup, theirsDup, "duplicate QML property")

	// Negative: duplicate child id across siblings
	oursID := strings.Replace(base, "    Button {\n        id: okBtn", "    Text { id: dupId }\n    Button {\n        id: okBtn", 1)
	theirsID := strings.Replace(base, "    Button {\n        id: okBtn", "    Label { id: dupId }\n    Button {\n        id: okBtn", 1)
	assertBraceAutoMergeFail(t, "ui/Main.qml", base, oursID, theirsID, "duplicate QML child id")

	// Negative: same binding conflict
	oursBind := strings.Replace(base, "width: 640", "width: 800", 1)
	theirsBind := strings.Replace(base, "width: 640", "width: 1024", 1)
	assertBraceAutoMergeFail(t, "ui/Main.qml", base, oursBind, theirsBind, "same binding conflict")

	// Negative: broken syntax
	assertBraceAutoMergeFail(t, "ui/Main.qml", base, ours+"\nItem {\n", theirs, "unbalanced brace")
}

// ---------------------------------------------------------------------------
// 9. SystemVerilog (.sv, .svh)
// ---------------------------------------------------------------------------

func TestBraceMergeSystemVerilog(t *testing.T) {
	base := "`timescale 1ns/1ps\n" +
		"`include \"defs.svh\"\n" +
		"import common_pkg::word_t;\n\n" +
		"module alu (\n" +
		"    input logic clk,\n" +
		"    input logic [7:0] a,\n" +
		"    output logic [7:0] y\n" +
		");\n" +
		"    localparam logic [7:0] ZERO = 8'h00;\n\n" +
		"    function automatic logic [7:0] pass_thru(input logic [7:0] v);\n" +
		"        return v;\n" +
		"    endfunction\n" +
		"endmodule : alu\n"

	ours := "`timescale 1ns/1ps\n" +
		"`include \"defs.svh\"\n" +
		"`include \"alu_ops.svh\"\n" +
		"import common_pkg::word_t;\n\n" +
		"module alu (\n" +
		"    input logic clk,\n" +
		"    input logic [7:0] a,\n" +
		"    output logic [7:0] y\n" +
		");\n" +
		"    localparam logic [7:0] ZERO = 8'h00;\n\n" +
		"    function automatic logic [7:0] pass_thru(input logic [7:0] v);\n" +
		"        return v;\n" +
		"    endfunction\n\n" +
		"    function automatic logic [7:0] inc(input logic [7:0] v);\n" +
		"        return v + 8'd1;\n" +
		"    endfunction\n" +
		"endmodule : alu\n\n" +
		"package extra_pkg;\n" +
		"    typedef logic [15:0] half_t;\n" +
		"endpackage\n"

	theirs := "`timescale 1ns/1ps\n" +
		"`include \"defs.svh\"\n" +
		"import common_pkg::word_t;\n" +
		"import math_pkg::add_op;\n\n" +
		"module alu (\n" +
		"    input logic clk,\n" +
		"    input logic [7:0] a,\n" +
		"    output logic [7:0] y\n" +
		");\n" +
		"    localparam logic [7:0] ZERO = 8'h00;\n" +
		"    logic [7:0] acc;\n\n" +
		"    function automatic logic [7:0] pass_thru(input logic [7:0] v);\n" +
		"        return v;\n" +
		"    endfunction\n\n" +
		"    task automatic clear();\n" +
		"        acc = '0;\n" +
		"    endtask\n" +
		"endmodule : alu\n\n" +
		"interface bus_if;\n" +
		"    logic valid;\n" +
		"endinterface\n"

	assertBraceAutoMergeOK(t, "rtl/alu.sv", base, ours, theirs,
		"`timescale 1ns/1ps",
		"`include \"alu_ops.svh\"",
		"import math_pkg::add_op;",
		"logic [7:0] acc;",
		"function automatic logic [7:0] inc",
		"task automatic clear()",
		"endmodule : alu",
		"package extra_pkg;",
		"interface bus_if;",
	)

	// .svh class member merging
	svhBase := "class Packet;\n    int id;\n    function void dump();\n    endfunction\nendclass\n"
	svhOurs := "class Packet;\n    int id;\n    int len;\n    function void dump();\n    endfunction\nendclass\n"
	svhTheirs := "class Packet;\n    int id;\n    function void dump();\n    endfunction\n    function int size();\n        return 0;\n    endfunction\nendclass\n"
	assertBraceAutoMergeOK(t, "rtl/packet.svh", svhBase, svhOurs, svhTheirs, "int len;", "function int size()")

	// Negative: `ifdef preprocessor hazard MUST fail safe!
	oursIfdef := "`ifdef SYNTHESIS\n" + ours + "`endif\n"
	assertBraceAutoMergeFail(t, "rtl/alu.sv", base, oursIfdef, theirs, "`ifdef hazard")

	// Negative: duplicate function
	oursDup := strings.Replace(base, "endmodule : alu", "    function void dup(); endfunction\nendmodule : alu", 1)
	theirsDup := strings.Replace(base, "endmodule : alu", "    function void dup(); return; endfunction\nendmodule : alu", 1)
	assertBraceAutoMergeFail(t, "rtl/alu.sv", base, oursDup, theirsDup, "duplicate SV function")

	// Negative: same-body conflict
	oursBody := strings.Replace(base, "return v;", "return ~v;", 1)
	theirsBody := strings.Replace(base, "return v;", "return v & 8'h0F;", 1)
	assertBraceAutoMergeFail(t, "rtl/alu.sv", base, oursBody, theirsBody, "same-member body conflict")

	// Negative: broken syntax (unclosed module)
	assertBraceAutoMergeFail(t, "rtl/alu.sv", base, ours+"\nmodule broken;\n", theirs, "unclosed module")
}

// ---------------------------------------------------------------------------
// 10. Devicetree Source (.dts)
// ---------------------------------------------------------------------------

func TestBraceMergeDTS(t *testing.T) {
	base := `/dts-v1/;

#include "soc.dtsi"

/ {
	model = "Acme Board";
	#address-cells = <1>;
	#size-cells = <1>;

	soc {
		uart0: serial@10000000 {
			compatible = "ns16550a";
			reg = <0x10000000 0x100>;
		};
	};
};

&uart0 {
	status = "okay";
};
`
	ours := `/dts-v1/;

#include "soc.dtsi"
#include <dt-bindings/gpio/gpio.h>

/ {
	model = "Acme Board";
	compatible = "acme,board-v1";
	#address-cells = <1>;
	#size-cells = <1>;

	soc {
		uart0: serial@10000000 {
			compatible = "ns16550a";
			reg = <0x10000000 0x100>;
			clock-frequency = <24000000>;
		};

		i2c0: i2c@10010000 {
			compatible = "snps,designware-i2c";
			reg = <0x10010000 0x100>;
		};
	};
};

&uart0 {
	status = "okay";
	current-speed = <115200>;
};

&spi0 {
	status = "okay";
};
`
	theirs := `/dts-v1/;

#include "soc.dtsi"
#include <dt-bindings/clock/clock.h>

/ {
	model = "Acme Board";
	#address-cells = <1>;
	#size-cells = <1>;

	soc {
		uart0: serial@10000000 {
			compatible = "ns16550a";
			reg = <0x10000000 0x100>;
			dma-coherent;
		};

		eth0: ethernet@10020000 {
			compatible = "snps,dwmac";
			mac-address = [00 11 22 33 44 55];
		};
	};
};

&uart0 {
	status = "okay";
	pinctrl-names = "default";
};

&gpio0 {
	status = "okay";
};
`
	assertBraceAutoMergeOK(t, "arch/arm64/boot/dts/acme.dts", base, ours, theirs,
		"/dts-v1/;",
		"#include <dt-bindings/gpio/gpio.h>",
		"#include <dt-bindings/clock/clock.h>",
		`compatible = "acme,board-v1";`,
		"clock-frequency = <24000000>;",
		"dma-coherent;",
		"i2c0: i2c@10010000",
		"eth0: ethernet@10020000",
		"current-speed = <115200>;",
		`pinctrl-names = "default";`,
		"&spi0",
		"&gpio0",
	)

	// Negative: #ifdef preprocessor hazard MUST fail safe!
	oursIfdef := strings.Replace(base, `#include "soc.dtsi"`, "#ifdef BOARD_REV2\n#include \"soc.dtsi\"\n#endif", 1)
	assertBraceAutoMergeFail(t, "arch/arm64/boot/dts/acme.dts", base, oursIfdef, theirs, "#ifdef hazard")

	// Negative: same property value conflict
	oursProp := strings.Replace(base, `status = "okay";`, `status = "disabled";`, 1)
	theirsProp := strings.Replace(base, `status = "okay";`, `status = "reserved";`, 1)
	assertBraceAutoMergeFail(t, "arch/arm64/boot/dts/acme.dts", base, oursProp, theirsProp, "same property conflict")

	// Negative: duplicate child node / label collision
	oursDup := strings.Replace(base, "&uart0 {", "&spi0 {\n\tstatus = \"okay\";\n};\n\n&uart0 {", 1)
	theirsDup := base + "\n&spi0 {\n\tstatus = \"disabled\";\n};\n"
	assertBraceAutoMergeFail(t, "arch/arm64/boot/dts/acme.dts", base, oursDup, theirsDup, "duplicate &spi0 ref with conflicting body")

	// Negative: broken syntax (unbalanced brace)
	assertBraceAutoMergeFail(t, "arch/arm64/boot/dts/acme.dts", base, ours+"\n&broken {\n", theirs, "unbalanced brace")
}

// ---------------------------------------------------------------------------
// Post-line-merge ValidateMerged tests (distant duplicates + no false positives)
// ---------------------------------------------------------------------------

func TestValidateMergedBraceLangs(t *testing.T) {
	// 1. Distant duplicate declaration caught after clean line merge (Kotlin)
	ktBase := `package app

fun a(): Int = 1

fun b(): Int = 2

fun c(): Int = 3
`
	ktOurs := strings.Replace(ktBase, "fun a(): Int = 1", "fun dup(x: Int): Int = x\n\nfun a(): Int = 1", 1)
	ktTheirs := ktBase + "\nfun dup(y: Int): Int = y + 1\n"
	ktMerged, clean := diffutil.Merge3([]byte(ktBase), []byte(ktOurs), []byte(ktTheirs), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for Kotlin distant duplicate test")
	}
	if reason, ok := ValidateMerged("App.kt", []byte(ktBase), []byte(ktOurs), []byte(ktTheirs), ktMerged); ok {
		t.Fatalf("expected ValidateMerged to catch distant duplicate Kotlin fun")
	} else if !strings.Contains(reason, "kotlin:") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// 2. Distant duplicate property inside DTS node caught after clean line merge
	dtsBase := `/dts-v1/;

&uart0 {
	compatible = "ns16550a";
	reg = <0x1000 0x100>;
	clock-frequency = <24000000>;
	current-speed = <115200>;
};
`
	dtsOurs := strings.Replace(dtsBase, `compatible = "ns16550a";`, "status = \"okay\";\n\tcompatible = \"ns16550a\";", 1)
	dtsTheirs := strings.Replace(dtsBase, `current-speed = <115200>;`, "current-speed = <115200>;\n\tstatus = \"disabled\";", 1)
	dtsMerged, clean := diffutil.Merge3([]byte(dtsBase), []byte(dtsOurs), []byte(dtsTheirs), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for DTS distant duplicate property test")
	}
	if reason, ok := ValidateMerged("board.dts", []byte(dtsBase), []byte(dtsOurs), []byte(dtsTheirs), dtsMerged); ok {
		t.Fatalf("expected ValidateMerged to catch distant duplicate DTS property")
	} else if !strings.Contains(reason, "dts:") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// 3. Distant duplicate Gleam function caught after clean line merge
	glBase := `pub fn a() -> Int { 1 }

pub fn b() -> Int { 2 }

pub fn c() -> Int { 3 }
`
	glOurs := "pub fn clash() -> Int { 10 }\n\n" + glBase
	glTheirs := glBase + "\npub fn clash() -> Int { 20 }\n"
	glMerged, clean := diffutil.Merge3([]byte(glBase), []byte(glOurs), []byte(glTheirs), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for Gleam distant duplicate test")
	}
	if reason, ok := ValidateMerged("mod.gleam", []byte(glBase), []byte(glOurs), []byte(glTheirs), glMerged); ok {
		t.Fatalf("expected ValidateMerged to catch distant duplicate Gleam fn")
	} else if !strings.Contains(reason, "gleam:") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// 4. Hard syntax gate: unbalanced delimiter introduced by line merge MUST fail
	if reason, ok := ValidateMerged("App.swift", []byte("func a() {}\n"), []byte("func a() {}\nfunc b() {}\n"), []byte("func a() {}\nfunc c() {}\n"), []byte("func a() {}\nfunc b() {\n")); ok {
		t.Fatalf("expected ValidateMerged to catch unbalanced brace in Swift")
	} else if !strings.Contains(reason, "swift:") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// 5. Conservative-parser subset guard (#75): NO false positives on valid out-of-subset constructs!
	// (a) Mixed HTML/PHP template edited on distant lines -> must NOT false-positive
	phpBase := "<html>\n<head><title>A</title></head>\n<body>\n<?php echo $x; ?>\n<p>mid1</p>\n<p>mid2</p>\n<p>mid3</p>\n<footer>v1</footer>\n</body>\n</html>\n"
	phpOurs := strings.Replace(phpBase, "<title>A</title>", "<title>B</title>", 1)
	phpTheirs := strings.Replace(phpBase, "<footer>v1</footer>", "<footer>v2</footer>", 1)
	phpMerged, clean := diffutil.Merge3([]byte(phpBase), []byte(phpOurs), []byte(phpTheirs), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for mixed PHP template")
	}
	if reason, ok := ValidateMerged("page.phtml", []byte(phpBase), []byte(phpOurs), []byte(phpTheirs), phpMerged); !ok {
		t.Fatalf("valid mixed HTML/PHP template must NOT false-positive, got %q", reason)
	}

	// (b) Scala 3 significant-indentation block introduced on one side + distant edit on other -> must NOT false-positive
	scBase := `package app

class A {
  def one: Int = 1
}

class B {
  def two: Int = 2
}

class C {
  def three: Int = 3
}
`
	scOurs := strings.Replace(scBase, "class A {\n  def one: Int = 1\n}", "class A:\n  def one: Int = 1", 1)
	scTheirs := scBase + "\nclass D {\n  def four: Int = 4\n}\n"
	scMerged, clean := diffutil.Merge3([]byte(scBase), []byte(scOurs), []byte(scTheirs), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for Scala 3 indentation test")
	}
	if reason, ok := ValidateMerged("App.scala", []byte(scBase), []byte(scOurs), []byte(scTheirs), scMerged); !ok {
		t.Fatalf("valid Scala 3 indentation block on one side must NOT false-positive, got %q", reason)
	}

	// (c) Valid multiple unnamed QML child items & multiple SV always_comb blocks -> must NOT false-positive
	svBase := `module top(input logic a, input logic b, output logic x, output logic y);
    always_comb begin
        x = a;
    end

    logic mid1;
    logic mid2;
    logic mid3;

    always_comb begin
        y = b;
    end
endmodule
`
	svOurs := strings.Replace(svBase, "x = a;", "x = ~a;", 1)
	svTheirs := strings.Replace(svBase, "y = b;", "y = ~b;", 1)
	svMerged, clean := diffutil.Merge3([]byte(svBase), []byte(svOurs), []byte(svTheirs), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for SV always_comb test")
	}
	if reason, ok := ValidateMerged("top.sv", []byte(svBase), []byte(svOurs), []byte(svTheirs), svMerged); !ok {
		t.Fatalf("multiple SV always_comb blocks must NOT false-positive, got %q", reason)
	}

	qmlBase := `import QtQuick 2.15

Column {
    Rectangle {
        color: "red"
    }

    property int pad: 4
    property int gap: 8
    property int margin: 12

    Rectangle {
        color: "blue"
    }
}
`
	qmlOurs := strings.Replace(qmlBase, `"red"`, `"green"`, 1)
	qmlTheirs := strings.Replace(qmlBase, `"blue"`, `"yellow"`, 1)
	qmlMerged, clean := diffutil.Merge3([]byte(qmlBase), []byte(qmlOurs), []byte(qmlTheirs), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for QML unnamed Rectangle test")
	}
	if reason, ok := ValidateMerged("View.qml", []byte(qmlBase), []byte(qmlOurs), []byte(qmlTheirs), qmlMerged); !ok {
		t.Fatalf("multiple unnamed QML child items must NOT false-positive, got %q", reason)
	}
}

func TestBraceMergeAdvancedEdgeCases(t *testing.T) {
	// Kotlin: @file annotation, nested block comments, raw triple string, companion object, enum class with methods, custom getter.
	ktBase := `@file:JvmName("StatusKt")
package acme

/* outer /* nested */ comment */
enum class Status {
    ACTIVE,
    INACTIVE;

    val raw: String
        get() = """{"s": "$name"}"""
}
`
	ktOurs := strings.Replace(ktBase, `get() = """{"s": "$name"}"""`, "get() = \"\"\"{\"s\": \"$name\"}\"\"\"\n\n    fun isActive(): Boolean = this == ACTIVE", 1)
	ktTheirs := strings.Replace(ktBase, `get() = """{"s": "$name"}"""`, "get() = \"\"\"{\"s\": \"$name\"}\"\"\"\n\n    companion object {\n        fun default(): Status = ACTIVE\n    }", 1)
	assertBraceAutoMergeOK(t, "Status.kt", ktBase, ktOurs, ktTheirs,
		`@file:JvmName("StatusKt")`,
		"fun isActive(): Boolean",
		"companion object",
	)

	// Swift: multiple extensions, enum cases, extended strings, and #if inside class body (fail-safe).
	swBase := `import Foundation

enum State {
    case idle
    case running(Int)
}

extension State: Equatable {
    var tag: String {
        return #"state-\#(self)"#
    }
}
`
	swOurs := strings.Replace(swBase, "case running(Int)", "case running(Int)\n    case failed(String)", 1)
	swTheirs := swBase + "\nextension State: CustomStringConvertible {\n    var description: String { return tag }\n}\n"
	assertBraceAutoMergeOK(t, "State.swift", swBase, swOurs, swTheirs,
		"case failed(String)",
		"extension State: CustomStringConvertible",
	)
	swPreprocInside := strings.Replace(swBase, "case running(Int)", "#if DEBUG\n    case debug\n#endif\n    case running(Int)", 1)
	assertBraceAutoMergeFail(t, "State.swift", swBase, swPreprocInside, swTheirs, "#if inside Swift enum")

	// Dart: enhanced enum + raw string + extension.
	dartBase := `enum Color {
  red,
  blue;

  String get hex => r'#000000';
}
`
	dartOurs := strings.Replace(dartBase, "String get hex => r'#000000';", "String get hex => r'#000000';\n\n  bool get isPrimary => true;", 1)
	dartTheirs := dartBase + "\nextension ColorName on Color {\n  String label() => name;\n}\n"
	assertBraceAutoMergeOK(t, "color.dart", dartBase, dartOurs, dartTheirs,
		"bool get isPrimary => true;",
		"extension ColorName on Color",
	)

	// Scala: package object, Scala 2 symbol literal, curried overloaded def.
	scBase := `package object util {
  val status = 'ok

  def parse(s: String)(radix: Int): Int = 0
}
`
	scOurs := strings.Replace(scBase, "def parse(s: String)(radix: Int): Int = 0", "def parse(s: String)(radix: Int): Int = 0\n\n  def parse(s: String)(strict: Boolean): Int = 1", 1)
	scTheirs := strings.Replace(scBase, "val status = 'ok", "val status = 'ok\n  val raw = \"\"\"hello \"world\"\"\"\"", 1)
	assertBraceAutoMergeOK(t, "package.scala", scBase, scOurs, scTheirs,
		"def parse(s: String)(strict: Boolean)",
		`val raw = """hello "world""""`,
	)

	// PHP: grouped use expansion, PHP 8 attributes, # comment vs #[Attr], heredoc, trailing ?>.
	phpBase := `<?php

namespace App;

use App\Models\{User, Post};

# Service class
#[Service('main')]
class Handler
{
    public function sql(): string
    {
        return <<<SQL
SELECT 1;
SQL;
    }
}
`
	phpOurs := strings.Replace(phpBase, "use App\\Models\\{User, Post};", "use App\\Models\\{User, Post, Comment};", 1)
	phpOurs = strings.Replace(phpOurs, "SQL;\n    }\n}", "SQL;\n    }\n\n    public function ping(): bool { return true; }\n}", 1)
	phpTheirs := strings.Replace(phpBase, "use App\\Models\\{User, Post};", "use App\\Models\\{User, Post, Tag};", 1)
	phpTheirs = strings.Replace(phpTheirs, "SQL;\n    }\n}", "SQL;\n    }\n\n    public function pong(): bool { return false; }\n}", 1)
	assertBraceAutoMergeOK(t, "Handler.php", phpBase, phpOurs, phpTheirs,
		"use App\\Models\\Comment;",
		"use App\\Models\\Tag;",
		"public function ping(): bool",
		"public function pong(): bool",
	)

	// Solidity: mapping state var, modifier, receive, fallback, constructor, second-line pragma hazard.
	solBase := `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

contract Bank {
    mapping(address => uint256) public balances;

    constructor() {}
}
`
	solOurs := strings.Replace(solBase, "constructor() {}", "constructor() {}\n\n    receive() external payable {}", 1)
	solTheirs := strings.Replace(solBase, "constructor() {}", "constructor() {}\n\n    modifier nonZero(uint256 x) { require(x > 0); _; }", 1)
	assertBraceAutoMergeOK(t, "Bank.sol", solBase, solOurs, solTheirs,
		"receive() external payable {}",
		"modifier nonZero(uint256 x)",
	)
	solPragmaAdd := strings.Replace(solBase, "pragma solidity ^0.8.20;", "pragma solidity ^0.8.20;\npragma abicoder v2;", 1)
	solPragmaBump := strings.Replace(solBase, "pragma solidity ^0.8.20;", "pragma solidity ^0.8.24;", 1)
	assertBraceAutoMergeFail(t, "Bank.sol", solBase, solPragmaAdd, solPragmaBump, "conflicting multi-pragma edits")

	// QML: pragma conflict fail-safe, grouped property, onClicked handler, template string.
	qmlBase := `import QtQuick 2.15

Item {
    anchors {
        fill: parent
    }
    onClicked: {
        console.log(` + "`clicked ${width}`" + `)
    }
}
`
	qmlOurs := strings.Replace(qmlBase, "fill: parent", "fill: parent\n        margins: 8", 1)
	qmlTheirs := strings.Replace(qmlBase, "fill: parent", "fill: parent\n        topMargin: 4", 1)
	assertBraceAutoMergeOK(t, "Panel.qml", qmlBase, qmlOurs, qmlTheirs, "margins: 8", "topMargin: 4")
	assertBraceAutoMergeFail(t, "Panel.qml", qmlBase, "pragma Singleton\n"+qmlBase, "pragma ComponentBehavior: Bound\n"+qmlBase, "conflicting QML pragma")

	// SystemVerilog: `ifdef inside module body MUST fail safe.
	svBase := "module top;\n    logic a;\nendmodule\n"
	svOurs := "module top;\n    logic a;\n`ifdef SIM\n    logic dbg;\n`endif\nendmodule\n"
	svTheirs := "module top;\n    logic a;\n    logic b;\nendmodule\n"
	assertBraceAutoMergeFail(t, "top.sv", svBase, svOurs, svTheirs, "`ifdef inside SV module")

	// DTS: duplicate label across distinct child nodes MUST fail safe; #ifdef inside node MUST fail safe.
	dtsBase := "/dts-v1/;\n\n/ {\n\tsoc {\n\t\tuart0: serial@1000 {\n\t\t\tstatus = \"okay\";\n\t\t};\n\t};\n};\n"
	dtsOurs := strings.Replace(dtsBase, "};\n\t};", "};\n\t\tshared: i2c@2000 {\n\t\t\tstatus = \"okay\";\n\t\t};\n\t};", 1)
	dtsTheirs := strings.Replace(dtsBase, "};\n\t};", "};\n\t\tshared: spi@3000 {\n\t\t\tstatus = \"okay\";\n\t\t};\n\t};", 1)
	assertBraceAutoMergeFail(t, "soc.dts", dtsBase, dtsOurs, dtsTheirs, "duplicate DTS label across nodes")

	dtsIfdef := strings.Replace(dtsBase, `status = "okay";`, "#ifdef USE_DMA\n\t\t\tdma-coherent;\n#endif\n\t\t\tstatus = \"okay\";", 1)
	assertBraceAutoMergeFail(t, "soc.dts", dtsBase, dtsIfdef, dtsTheirs, "#ifdef inside DTS node")

	// JVM erasure & Solidity ABI alias collisions MUST fail safe!
	assertBraceAutoMergeFail(t, "Erasure.kt",
		"package p\n\nfun base() = 1\n",
		"package p\n\nfun base() = 1\nfun handle(xs: List<Int>) = xs.size\n",
		"package p\n\nfun base() = 1\nfun handle(xs: List<String>) = xs.size\n",
		"Kotlin JVM generic erasure clash",
	)
	assertBraceAutoMergeFail(t, "Nullable.kt",
		"package p\n\nfun base() = 1\n",
		"package p\n\nfun base() = 1\nfun show(s: String) = s\n",
		"package p\n\nfun base() = 1\nfun show(s: String?) = s\n",
		"Kotlin nullable JVM signature clash",
	)
	assertBraceAutoMergeFail(t, "Erasure.scala",
		"package p\n\nobject M {\n  def base: Int = 1\n}\n",
		"package p\n\nobject M {\n  def base: Int = 1\n  def f(xs: List[Int]): Int = 1\n}\n",
		"package p\n\nobject M {\n  def base: Int = 1\n  def f(xs: List[String]): Int = 2\n}\n",
		"Scala JVM generic erasure clash",
	)
	assertBraceAutoMergeFail(t, "Alias.sol",
		"// SPDX-License-Identifier: MIT\npragma solidity ^0.8.20;\n\ncontract C {\n    function a() external {}\n}\n",
		"// SPDX-License-Identifier: MIT\npragma solidity ^0.8.20;\n\ncontract C {\n    function a() external {}\n    function pay(uint x) external {}\n}\n",
		"// SPDX-License-Identifier: MIT\npragma solidity ^0.8.20;\n\ncontract C {\n    function a() external {}\n    function pay(uint256 x) external {}\n}\n",
		"Solidity uint vs uint256 ABI alias clash",
	)
}
