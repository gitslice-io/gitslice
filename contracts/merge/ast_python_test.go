package merge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergePythonConcurrentImportsAndFutureOrdering(t *testing.T) {
	base := `#!/usr/bin/env python3
"""Service utilities."""

import os
from typing import (
    Any,
    Dict,
)


def greet(name: str) -> str:
    return f"hi {name} ({os.name})"


def helper() -> Dict[str, Any]:
    return {}
`
	ours := `#!/usr/bin/env python3
"""Service utilities."""

from __future__ import annotations

import json
import os
from typing import (
    Any,
    Dict,
    Optional,
)


def greet(name: str) -> str:
    return json.dumps({"name": name, "os": os.name})


def helper() -> Dict[str, Any]:
    return {}
`
	theirs := `#!/usr/bin/env python3
"""Service utilities."""

import os
import re
from typing import (
    Any,
    Dict,
    List,
)


def greet(name: str) -> str:
    return f"hi {name} ({os.name})"


def helper() -> Dict[str, Any]:
    return {"matches": re.findall(r"\w+", "ok")}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Python imports")
	}

	got, ok := TryAutoMerge("/acme/py/svc.py", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Python structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"#!/usr/bin/env python3",
		`"""Service utilities."""`,
		"from __future__ import annotations",
		"import json",
		"import os",
		"import re",
		"from typing import (\n",
		"    Any,\n",
		"    Dict,\n",
		"    List,\n",
		"    Optional,\n",
		"json.dumps(",
		`re.findall(r"\w+", "ok")`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Python missing %q:\n%s", want, out)
		}
	}
	// `from __future__` MUST come after module docstring and BEFORE all other imports.
	docIdx := strings.Index(out, `"""Service utilities."""`)
	futureIdx := strings.Index(out, "from __future__ import annotations")
	importOSIdx := strings.Index(out, "import os")
	if !(docIdx < futureIdx && futureIdx < importOSIdx) {
		t.Fatalf("expected docstring < from __future__ < import os:\n%s", out)
	}
}

func TestTryAutoMergePythonRelativeAndDottedImports(t *testing.T) {
	base := `import os.path
from ..models import User


def load() -> User:
    return User(os.path.sep)
`
	ours := `import os.path
import os.environ
from ..models import Role, User


def load() -> User:
    return User(os.path.sep)
`
	theirs := `import os.path
from ..models import Team, User
from .utils import clean


def load() -> User:
    return User(clean(os.path.sep))
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict")
	}

	got, ok := TryAutoMerge("/acme/py/loader.py", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean merge for relative and dotted Python imports")
	}
	out := string(got)
	for _, want := range []string{
		"import os.path",
		"import os.environ",
		"from ..models import Role, Team, User",
		"from .utils import clean",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Python missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergePythonConcurrentEOFDefsClassesDecoratorsAndAssigns(t *testing.T) {
	base := `from dataclasses import dataclass

DEFAULT_PORT = 8080


def base_fn(x: int) -> int:
    """Return x + 1."""
    return x + 1
`
	ours := `from dataclasses import dataclass
from functools import lru_cache

DEFAULT_PORT = 8080
MAX_RETRIES: int = 3


def base_fn(x: int) -> int:
    """Return x + 1."""
    return x + 1


# Cached formatter with decorators and triple-quoted f-string.
@lru_cache(maxsize=64)
def format_item(item: dict[str, str]) -> str:
    msg = f"""item: {item['id']} # not a comment"""
    return msg


async def fetch_async(url: str) -> str:
    return url
`
	theirs := `from dataclasses import dataclass

DEFAULT_PORT = 8080


def base_fn(x: int) -> int:
    """Return x + 1."""
    return x + 1


# User record model.
@dataclass(
    frozen=True,
)
class User:
    name: str
    email: str

    def display(self) -> str:
        return f"{self.name} <{self.email}>"
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent EOF Python definitions")
	}

	got, ok := TryAutoMerge("/acme/py/models.py", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Python Stage 2 merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"from dataclasses import dataclass",
		"from functools import lru_cache",
		"DEFAULT_PORT = 8080",
		"MAX_RETRIES: int = 3",
		"# Cached formatter with decorators and triple-quoted f-string.",
		"@lru_cache(maxsize=64)",
		"def format_item(",
		"async def fetch_async(",
		"# User record model.",
		"@dataclass(",
		"class User:",
		"def display(self) -> str:",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Python missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergePythonStubFileAndMainGuardAndDedup(t *testing.T) {
	// .pyi stub file
	stubBase := `VERSION: str

def alpha(x: int) -> str: ...
`
	stubOurs := `VERSION: str

def alpha(x: int) -> str: ...

def beta(y: str) -> int: ...
`
	stubTheirs := `VERSION: str

def alpha(x: int) -> str: ...

class Gamma: ...
`
	gotStub, ok := TryAutoMerge("/acme/py/types.pyi", []byte(stubBase), []byte(stubOurs), []byte(stubTheirs))
	if !ok {
		t.Fatal("expected .pyi stub auto-merge to succeed")
	}
	for _, want := range []string{"VERSION: str", "def alpha(", "def beta(", "class Gamma: ..."} {
		if !strings.Contains(string(gotStub), want) {
			t.Fatalf("merged .pyi missing %q:\n%s", want, string(gotStub))
		}
	}

	// Untouched `if __name__ == "__main__":` anchor + deduplicated shared def
	base := `def run() -> None:
    pass


if __name__ == "__main__":
    run()
`
	ours := `def run() -> None:
    pass


def shared() -> int:
    return 1


def ours_only() -> int:
    return 2


if __name__ == "__main__":
    run()
`
	theirs := `def run() -> None:
    pass


def shared() -> int:
    return 1


def theirs_only() -> int:
    return 3


if __name__ == "__main__":
    run()
`
	got, ok := TryAutoMerge("/acme/py/cli.py", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean merge with untouched __main__ guard and identical shared()")
	}
	out := string(got)
	if strings.Count(out, "def shared()") != 1 {
		t.Fatalf("expected shared() once:\n%s", out)
	}
	for _, want := range []string{"def ours_only()", "def theirs_only()", `if __name__ == "__main__":`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergePythonLineContinuationAndBaseWithoutImports(t *testing.T) {
	base := `def calc(a: int, b: int) -> int:
    total = a + \
        b
    return total
`
	ours := `import math


def calc(a: int, b: int) -> int:
    total = a + \
        b
    return total


def root(x: float) -> float:
    return math.sqrt(x)
`
	theirs := `import os


def calc(a: int, b: int) -> int:
    total = a + \
        b
    return total


def pid() -> int:
    return os.getpid()
`
	got, ok := TryAutoMerge("cont.py", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean merge with line continuations and base without imports")
	}
	out := string(got)
	for _, want := range []string{"import math", "import os", "def root(", "def pid("} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergePythonFailSafeCases(t *testing.T) {
	t.Run("same function body edited differently", func(t *testing.T) {
		base := "def calc(x):\n    return x + 1\n"
		ours := "def calc(x):\n    return x + 2\n"
		theirs := "def calc(x):\n    return x * 3\n"
		if got, ok := TryAutoMerge("calc.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe, got:\n%s", string(got))
		}
	})

	t.Run("duplicate new symbol name across def and class", func(t *testing.T) {
		base := "def a():\n    return 1\n"
		ours := "def a():\n    return 1\n\ndef Thing():\n    return 2\n"
		theirs := "def a():\n    return 1\n\nclass Thing:\n    pass\n"
		if got, ok := TryAutoMerge("dup.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate symbol name, got:\n%s", string(got))
		}
	})

	t.Run("conflicting import alias", func(t *testing.T) {
		base := "def a():\n    return 1\n"
		ours := "import numpy as np\n\ndef a():\n    return np.zeros(1)\n"
		theirs := "import numpy as num\n\ndef a():\n    return 1\n\ndef b():\n    return num.ones(1)\n"
		if got, ok := TryAutoMerge("alias.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on conflicting import alias, got:\n%s", string(got))
		}
	})

	t.Run("conflicting from-import local binding across modules", func(t *testing.T) {
		base := "def a():\n    return 1\n"
		ours := "from pkg_a import Client\n\ndef a():\n    return 1\n\ndef b():\n    return Client()\n"
		theirs := "from pkg_b import Client\n\ndef a():\n    return 1\n\ndef c():\n    return Client()\n"
		if got, ok := TryAutoMerge("local.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on colliding local binding, got:\n%s", string(got))
		}
	})

	t.Run("star wildcard import fails safe", func(t *testing.T) {
		base := "from pkg import *\n\ndef a():\n    return 1\n"
		ours := "from pkg import *\nimport os\n\ndef a():\n    return 1\n"
		theirs := "from pkg import *\nimport sys\n\ndef a():\n    return 1\n"
		if got, ok := TryAutoMerge("star.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on star import, got:\n%s", string(got))
		}
	})

	t.Run("interleaved executable statement before import fails safe", func(t *testing.T) {
		base := "import sys\nsys.path.append('.')\nimport app\n\ndef a():\n    return 1\n"
		ours := "import sys\nsys.path.append('.')\nimport app\nimport os\n\ndef a():\n    return 1\n"
		theirs := "import sys\nsys.path.append('.')\nimport app\nimport re\n\ndef a():\n    return 1\n"
		if got, ok := TryAutoMerge("interleaved.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on interleaved import, got:\n%s", string(got))
		}
	})

	t.Run("comment inside edited parenthesized import fails safe", func(t *testing.T) {
		base := "from pkg import (\n    a,  # keep\n)\n\ndef f():\n    return a\n"
		ours := "from pkg import (\n    a,  # keep\n    b,\n)\n\ndef f():\n    return a\n"
		theirs := "from pkg import (\n    a,  # keep\n    c,\n)\n\ndef f():\n    return a\n"
		if got, ok := TryAutoMerge("impcmt.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on inline comment in edited import, got:\n%s", string(got))
		}
	})

	t.Run("mixed tabs and spaces indentation fails safe", func(t *testing.T) {
		base := "def a():\n    return 1\n"
		ours := "def a():\n    return 1\n\ndef b():\n\treturn 2\n"
		theirs := "def a():\n    return 1\n\ndef c():\n    return 3\n"
		if got, ok := TryAutoMerge("tabs.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on mixed tabs/spaces, got:\n%s", string(got))
		}
	})

	t.Run("both sides edit module-level control flow fails safe", func(t *testing.T) {
		base := "if DEBUG:\n    setup(0)\n"
		ours := "if DEBUG:\n    setup(1)\n"
		theirs := "if DEBUG:\n    setup(2)\n"
		if got, ok := TryAutoMerge("ctrl.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on module-level if conflict, got:\n%s", string(got))
		}
	})

	t.Run("both sides edit __main__ guard fails safe", func(t *testing.T) {
		base := "if __name__ == \"__main__\":\n    run(0)\n"
		ours := "if __name__ == \"__main__\":\n    run(1)\n"
		theirs := "if __name__ == \"__main__\":\n    run(2)\n"
		if got, ok := TryAutoMerge("main.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on __main__ guard conflict, got:\n%s", string(got))
		}
	})

	t.Run("unterminated triple-quoted string fails safe", func(t *testing.T) {
		base := "def a():\n    return 1\n"
		ours := "def a():\n    return 1\n\ndef b():\n    return \"\"\"unclosed\n"
		theirs := "def a():\n    return 1\n\ndef c():\n    return 3\n"
		if got, ok := TryAutoMerge("broken.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on unterminated triple-quoted string, got:\n%s", string(got))
		}
	})

	t.Run("delete vs modify same def fails safe", func(t *testing.T) {
		base := "def keep():\n    return 1\n\ndef old():\n    return 2\n"
		ours := "def keep():\n    return 1\n"
		theirs := "def keep():\n    return 1\n\ndef old():\n    return 3\n"
		if got, ok := TryAutoMerge("delmod.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on delete vs modify, got:\n%s", string(got))
		}
	})

	t.Run("floating comment between defs fails safe in Stage 2", func(t *testing.T) {
		base := "A = 1\n\n# Section header\n\nB = 2\n"
		ours := "A = 1\n\n# Section header\n\nB = 2\nC = 3\n"
		theirs := "A = 1\n\n# Section header\n\nB = 2\nD = 4\n"
		if got, ok := TryAutoMerge("float.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on floating comment, got:\n%s", string(got))
		}
	})
}

func TestParseRealRepoPythonFiles(t *testing.T) {
	candidates := []string{
		filepath.Join("..", "..", "ops", "vm", "monitoring", "vm-metrics.py"),
		filepath.Join("..", "..", "ops", "automation", "gentrigger.py"),
		filepath.Join("..", "..", "tests", "bench", "workspace_bench.py"),
		filepath.Join("..", "..", "tests", "bench", "customer_shape_bench.py"),
	}
	parsed := 0
	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		norm, ok := tsPyNormalizeLineEndings(data)
		if !ok {
			t.Fatalf("%s: bad line endings", p)
		}
		if _, ok := parsePyFileForMerge(p, norm); !ok {
			t.Fatalf("%s: parsePyFileForMerge failed", p)
		}
		parsed++
	}
	if parsed == 0 {
		t.Skip("no repo Python scripts found")
	}
}

func TestTryAutoMergePythonClassSiblingMembers(t *testing.T) {
	t.Run("Python class sibling methods (eval scenario)", func(t *testing.T) {
		base := `class UserRepo:
    def __init__(self, rows: dict):
        self._rows = rows

    def get(self, user_id: str):
        return self._rows.get(user_id)
`
		ours := `class UserRepo:
    def __init__(self, rows: dict):
        self._rows = rows

    def get(self, user_id: str):
        return self._rows.get(user_id)

    def exists(self, user_id: str) -> bool:
        return user_id in self._rows
`
		theirs := `class UserRepo:
    def __init__(self, rows: dict):
        self._rows = rows

    def get(self, user_id: str):
        return self._rows.get(user_id)

    def count(self) -> int:
        return len(self._rows)
`
		got, ok := TryAutoMerge("app/repository.py", []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatal("expected Python class sibling methods to auto-merge cleanly")
		}
		out := string(got)
		for _, want := range []string{"def __init__(self, rows: dict):", "def get(self, user_id: str):", "def exists(self, user_id: str) -> bool:", "def count(self) -> int:"} {
			if !strings.Contains(out, want) {
				t.Fatalf("merged Python class missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("decorated property, setter, async def, and class assignments merge cleanly", func(t *testing.T) {
		base := `class Account:
    """Account model."""

    role: str = "member"

    @property
    def balance(self) -> int:
        return self._balance
`
		ours := `class Account:
    """Account model."""

    role: str = "member"
    tier: int = 1

    @property
    def balance(self) -> int:
        return self._balance

    @balance.setter
    def balance(self, value: int) -> None:
        self._balance = value
`
		theirs := `class Account:
    """Account model."""

    role: str = "member"

    @property
    def balance(self) -> int:
        return self._balance

    @classmethod
    async def load(cls, account_id: str):
        return cls()
`
		got, ok := TryAutoMerge("account.py", []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatal("expected Python decorated property/setter/async methods to merge cleanly")
		}
		out := string(got)
		for _, want := range []string{`"""Account model."""`, "tier: int = 1", "@property", "@balance.setter", "@classmethod", "async def load("} {
			if !strings.Contains(out, want) {
				t.Fatalf("merged Python class missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("same method edited differently fails safe", func(t *testing.T) {
		base := `class Quota:
    def limit(self) -> int:
        return 100
`
		ours := `class Quota:
    def limit(self) -> int:
        return 200
`
		theirs := `class Quota:
    def limit(self) -> int:
        return 500
`
		if got, ok := TryAutoMerge("quota.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same Python method edit, got:\n%s", string(got))
		}
	})

	t.Run("duplicate method name added by both sides fails safe", func(t *testing.T) {
		base := `class Repo:
    def get(self):
        return 1
`
		ours := `class Repo:
    def get(self):
        return 1

    def save(self):
        return "ours"
`
		theirs := `class Repo:
    def get(self):
        return 1

    def save(self):
        return "theirs"
`
		if got, ok := TryAutoMerge("dup.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on duplicate Python method name, got:\n%s", string(got))
		}
	})

	t.Run("control flow edited on both sides inside class fails safe", func(t *testing.T) {
		base := `class Config:
    if True:
        MODE = "a"

    def get(self):
        return self.MODE
`
		ours := `class Config:
    if True:
        MODE = "b"

    def get(self):
        return self.MODE
`
		theirs := `class Config:
    if True:
        MODE = "c"

    def get(self):
        return self.MODE
`
		if got, ok := TryAutoMerge("ctrl.py", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when control flow inside class edited on both sides, got:\n%s", string(got))
		}
	})
}
