package main

// BuildCorpus returns the full 66-scenario multi-language merge evaluation corpus:
//   - Category A (42 scenarios): compatible concurrent edits across all 15 formats
//     supported by Gitslice, where line-level diff3 reports a false conflict.
//     Includes 3 intra-function expression/literal stretch scenarios to fairly test
//     where expression-level tree mergers may outperform declaration-level mergers.
//   - Category B (24 scenarios): semantic hazards & true conflicts (22 adjacent/overlapping
//   - 2 non-adjacent semantic collisions) that must NOT silently produce broken code.
func BuildCorpus() []Scenario {
	var out []Scenario
	out = append(out, categoryAScenarios()...)
	out = append(out, categoryBScenarios()...)
	return out
}

func categoryAScenarios() []Scenario {
	return []Scenario{
		// ==================== GO (4) ====================
		{
			ID:          "go_imports_and_eof_funcs",
			Language:    "Go",
			FilePath:    "pkg/service/handler.go",
			Category:    CategoryCompatible,
			Subcategory: "imports+eof_funcs",
			Description: "Concurrent Go import additions and two distinct functions appended at EOF",
			Base: `package service

import (
	"fmt"
)

func Greet(name string) string {
	return fmt.Sprintf("hello %s", name)
}
`,
			Ours: `package service

import (
	"fmt"
	"strings"
)

func Greet(name string) string {
	return fmt.Sprintf("hello %s", name)
}

func Shout(name string) string {
	return strings.ToUpper(Greet(name))
}
`,
			Theirs: `package service

import (
	"fmt"
	"time"
)

func Greet(name string) string {
	return fmt.Sprintf("hello %s", name)
}

func Timestamped(name string) string {
	return fmt.Sprintf("%s @ %s", name, time.Now().Format(time.RFC3339))
}
`,
			MustContain: []string{`"strings"`, `"time"`, "func Shout(", "func Timestamped("},
		},
		{
			ID:          "go_struct_methods_eof",
			Language:    "Go",
			FilePath:    "pkg/model/user.go",
			Category:    CategoryCompatible,
			Subcategory: "methods_eof",
			Description: "Concurrent distinct receiver methods appended to the same Go struct file",
			Base: `package model

type User struct {
	ID    string
	Email string
	Admin bool
}

func (u User) Key() string {
	return "user:" + u.ID
}
`,
			Ours: `package model

type User struct {
	ID    string
	Email string
	Admin bool
}

func (u User) Key() string {
	return "user:" + u.ID
}

func (u User) IsAdmin() bool {
	return u.Admin
}
`,
			Theirs: `package model

type User struct {
	ID    string
	Email string
	Admin bool
}

func (u User) Key() string {
	return "user:" + u.ID
}

func (u User) DisplayEmail() string {
	return u.Email
}
`,
			MustContain: []string{"func (u User) IsAdmin()", "func (u User) DisplayEmail()"},
		},
		{
			ID:          "go_types_and_consts_eof",
			Language:    "Go",
			FilePath:    "pkg/config/defaults.go",
			Category:    CategoryCompatible,
			Subcategory: "types_consts_eof",
			Description: "Concurrent new Go type and constant declarations appended at EOF",
			Base: `package config

const DefaultTimeoutSec = 30

type BaseConfig struct {
	Env string
}
`,
			Ours: `package config

const DefaultTimeoutSec = 30

type BaseConfig struct {
	Env string
}

const DefaultRetryCount = 3

type RetryPolicy struct {
	MaxAttempts int
}
`,
			Theirs: `package config

const DefaultTimeoutSec = 30

type BaseConfig struct {
	Env string
}

const DefaultBurstLimit = 64

type RateLimit struct {
	Burst int
}
`,
			MustContain: []string{"DefaultRetryCount = 3", "type RetryPolicy struct", "DefaultBurstLimit = 64", "type RateLimit struct"},
		},
		{
			ID:          "go_intra_func_map_literal",
			Language:    "Go",
			FilePath:    "pkg/routes/registry.go",
			Category:    CategoryCompatible,
			Subcategory: "intra_func_literal",
			StretchCase: true,
			Description: "Stretch: two agents append distinct entries to the same map literal inside one Go function",
			Base: `package routes

func DefaultHeaders() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-App":        "gitslice",
	}
}
`,
			Ours: `package routes

func DefaultHeaders() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-App":        "gitslice",
		"X-Region":     "us-west-2",
	}
}
`,
			Theirs: `package routes

func DefaultHeaders() map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-App":        "gitslice",
		"X-Trace":      "enabled",
	}
}
`,
			MustContain: []string{`"X-Region"`, `"us-west-2"`, `"X-Trace"`, `"enabled"`},
		},

		// ==================== TYPESCRIPT / TSX (4) ====================
		{
			ID:          "ts_imports_and_exports",
			Language:    "TypeScript/TSX",
			FilePath:    "src/service/orders.ts",
			Category:    CategoryCompatible,
			Subcategory: "imports+eof_exports",
			Description: "Concurrent TypeScript imports and two exported functions appended at EOF",
			Base: `import { Order } from "./types";

export function orderTotal(order: Order): number {
  return order.items.reduce((sum, item) => sum + item.price, 0);
}
`,
			Ours: `import { Order } from "./types";
import { formatCurrency } from "./money";

export function orderTotal(order: Order): number {
  return order.items.reduce((sum, item) => sum + item.price, 0);
}

export function formattedTotal(order: Order): string {
  return formatCurrency(orderTotal(order));
}
`,
			Theirs: `import { Order } from "./types";
import { applyDiscount } from "./promo";

export function orderTotal(order: Order): number {
  return order.items.reduce((sum, item) => sum + item.price, 0);
}

export function discountedTotal(order: Order, code: string): number {
  return applyDiscount(orderTotal(order), code);
}
`,
			MustContain: []string{"formatCurrency", "applyDiscount", "export function formattedTotal", "export function discountedTotal"},
		},
		{
			ID:          "tsx_components_and_imports",
			Language:    "TypeScript/TSX",
			FilePath:    "src/components/Badge.tsx",
			Category:    CategoryCompatible,
			Subcategory: "tsx_exports",
			Description: "Concurrent TSX imports and two new exported React components at EOF",
			Base: `import React from "react";

export function Badge({ label }: { label: string }) {
  return <span className="badge">{label}</span>;
}
`,
			Ours: `import React from "react";
import { IconCheck } from "./icons";

export function Badge({ label }: { label: string }) {
  return <span className="badge">{label}</span>;
}

export function VerifiedBadge({ label }: { label: string }) {
  return (
    <span className="badge verified">
      <IconCheck />
      {label}
    </span>
  );
}
`,
			Theirs: `import React from "react";
import { IconWarn } from "./icons";

export function Badge({ label }: { label: string }) {
  return <span className="badge">{label}</span>;
}

export function WarningBadge({ label }: { label: string }) {
  return (
    <span className="badge warning">
      <IconWarn />
      {label}
    </span>
  );
}
`,
			MustContain: []string{"IconCheck", "IconWarn", "export function VerifiedBadge", "export function WarningBadge"},
		},
		{
			ID:          "ts_class_sibling_methods",
			Language:    "TypeScript/TSX",
			FilePath:    "src/client/api.ts",
			Category:    CategoryCompatible,
			Subcategory: "class_methods",
			Description: "Concurrent distinct methods appended inside a TypeScript class",
			Base: `export class ApiClient {
  constructor(private readonly baseUrl: string) {}

  healthUrl(): string {
    return this.baseUrl + "/health";
  }
}
`,
			Ours: `export class ApiClient {
  constructor(private readonly baseUrl: string) {}

  healthUrl(): string {
    return this.baseUrl + "/health";
  }

  usersUrl(): string {
    return this.baseUrl + "/users";
  }
}
`,
			Theirs: `export class ApiClient {
  constructor(private readonly baseUrl: string) {}

  healthUrl(): string {
    return this.baseUrl + "/health";
  }

  metricsUrl(): string {
    return this.baseUrl + "/metrics";
  }
}
`,
			MustContain: []string{"usersUrl(): string", "metricsUrl(): string"},
		},
		{
			ID:          "ts_intra_func_object_literal",
			Language:    "TypeScript/TSX",
			FilePath:    "src/config/options.ts",
			Category:    CategoryCompatible,
			Subcategory: "intra_func_literal",
			StretchCase: true,
			Description: "Stretch: two agents append distinct properties to a returned object literal inside one TS function",
			Base: `export function defaultOptions() {
  return {
    timeoutMs: 5000,
    retries: 2,
  };
}
`,
			Ours: `export function defaultOptions() {
  return {
    timeoutMs: 5000,
    retries: 2,
    keepAlive: true,
  };
}
`,
			Theirs: `export function defaultOptions() {
  return {
    timeoutMs: 5000,
    retries: 2,
    compression: "gzip",
  };
}
`,
			MustContain: []string{"keepAlive: true", `compression: "gzip"`},
		},

		// ==================== JAVASCRIPT (3) ====================
		{
			ID:          "js_esm_imports_and_exports",
			Language:    "JavaScript",
			FilePath:    "lib/strings.mjs",
			Category:    CategoryCompatible,
			Subcategory: "esm_imports+exports",
			Description: "Concurrent ESM imports and exported functions appended at EOF in JS",
			Base: `import { normalize } from "./core.mjs";

export function clean(text) {
  return normalize(text).trim();
}
`,
			Ours: `import { normalize } from "./core.mjs";
import { slugify } from "./slug.mjs";

export function clean(text) {
  return normalize(text).trim();
}

export function toSlug(text) {
  return slugify(clean(text));
}
`,
			Theirs: `import { normalize } from "./core.mjs";
import { truncate } from "./clip.mjs";

export function clean(text) {
  return normalize(text).trim();
}

export function preview(text) {
  return truncate(clean(text), 80);
}
`,
			MustContain: []string{"slugify", "truncate", "export function toSlug", "export function preview"},
		},
		{
			ID:          "js_class_sibling_methods",
			Language:    "JavaScript",
			FilePath:    "lib/store.js",
			Category:    CategoryCompatible,
			Subcategory: "class_methods",
			Description: "Concurrent sibling methods appended at the end of a JavaScript class",
			Base: `export class MemoryStore {
  constructor() {
    this.map = new Map();
  }

  get(key) {
    return this.map.get(key);
  }
}
`,
			Ours: `export class MemoryStore {
  constructor() {
    this.map = new Map();
  }

  get(key) {
    return this.map.get(key);
  }

  set(key, value) {
    this.map.set(key, value);
  }
}
`,
			Theirs: `export class MemoryStore {
  constructor() {
    this.map = new Map();
  }

  get(key) {
    return this.map.get(key);
  }

  has(key) {
    return this.map.has(key);
  }
}
`,
			MustContain: []string{"set(key, value)", "has(key)"},
		},
		{
			ID:          "js_commonjs_functions",
			Language:    "JavaScript",
			FilePath:    "lib/legacy.cjs",
			Category:    CategoryCompatible,
			Subcategory: "cjs_functions",
			Description: "Concurrent top-level functions appended in a CommonJS module",
			Base: `function ping() {
  return "pong";
}
`,
			Ours: `function ping() {
  return "pong";
}

function version() {
  return "1.0.0";
}
`,
			Theirs: `function ping() {
  return "pong";
}

function uptime() {
  return process.uptime();
}
`,
			MustContain: []string{"function version()", "function uptime()"},
		},

		// ==================== PYTHON (4) ====================
		{
			ID:          "py_imports_and_eof_defs",
			Language:    "Python",
			FilePath:    "app/handlers.py",
			Category:    CategoryCompatible,
			Subcategory: "imports+eof_defs",
			Description: "Concurrent Python imports and two new top-level def functions appended at EOF",
			Base: `import json


def encode_event(payload: dict) -> str:
    return json.dumps(payload, sort_keys=True)
`,
			Ours: `import json
import hashlib


def encode_event(payload: dict) -> str:
    return json.dumps(payload, sort_keys=True)


def hash_event(payload: dict) -> str:
    return hashlib.sha256(encode_event(payload).encode()).hexdigest()
`,
			Theirs: `import json
import base64


def encode_event(payload: dict) -> str:
    return json.dumps(payload, sort_keys=True)


def b64_event(payload: dict) -> str:
    return base64.b64encode(encode_event(payload).encode()).decode()
`,
			MustContain: []string{"import hashlib", "import base64", "def hash_event(", "def b64_event("},
		},
		{
			ID:          "py_class_sibling_methods",
			Language:    "Python",
			FilePath:    "app/repository.py",
			Category:    CategoryCompatible,
			Subcategory: "class_methods",
			Description: "Concurrent distinct methods appended inside a Python class",
			Base: `class UserRepo:
    def __init__(self, rows: dict):
        self._rows = rows

    def get(self, user_id: str):
        return self._rows.get(user_id)
`,
			Ours: `class UserRepo:
    def __init__(self, rows: dict):
        self._rows = rows

    def get(self, user_id: str):
        return self._rows.get(user_id)

    def exists(self, user_id: str) -> bool:
        return user_id in self._rows
`,
			Theirs: `class UserRepo:
    def __init__(self, rows: dict):
        self._rows = rows

    def get(self, user_id: str):
        return self._rows.get(user_id)

    def count(self) -> int:
        return len(self._rows)
`,
			MustContain: []string{"def exists(self", "def count(self"},
		},
		{
			ID:          "py_decorated_async_defs",
			Language:    "Python",
			FilePath:    "app/routes.py",
			Category:    CategoryCompatible,
			Subcategory: "decorated_async_defs",
			Description: "Concurrent decorated async def endpoints appended at EOF",
			Base: `from app.router import router


@router.get("/health")
async def health():
    return {"ok": True}
`,
			Ours: `from app.router import router


@router.get("/health")
async def health():
    return {"ok": True}


@router.get("/ready")
async def ready():
    return {"ready": True}
`,
			Theirs: `from app.router import router


@router.get("/health")
async def health():
    return {"ok": True}


@router.get("/version")
async def version():
    return {"version": "2.1.0"}
`,
			MustContain: []string{`@router.get("/ready")`, "async def ready()", `@router.get("/version")`, "async def version()"},
		},
		{
			ID:          "py_dict_literal_in_func",
			Language:    "Python",
			FilePath:    "app/settings.py",
			Category:    CategoryCompatible,
			Subcategory: "intra_func_literal",
			StretchCase: true,
			Description: "Stretch: two agents append distinct entries to a dict literal inside one Python function",
			Base: `def build_defaults() -> dict:
    return {
        "timeout": 30,
        "retries": 3,
    }
`,
			Ours: `def build_defaults() -> dict:
    return {
        "timeout": 30,
        "retries": 3,
        "pool_size": 16,
    }
`,
			Theirs: `def build_defaults() -> dict:
    return {
        "timeout": 30,
        "retries": 3,
        "keepalive": True,
    }
`,
			MustContain: []string{`"pool_size": 16`, `"keepalive": True`},
		},

		// ==================== RUST (3) ====================
		{
			ID:          "rs_uses_and_eof_fns",
			Language:    "Rust",
			FilePath:    "src/lib.rs",
			Category:    CategoryCompatible,
			Subcategory: "uses+eof_fns",
			Description: "Concurrent Rust use imports and two pub fn items appended at EOF",
			Base: `use std::fmt;

pub fn greet(name: &str) -> String {
    format!("hello {}", name)
}
`,
			Ours: `use std::fmt;
use std::collections::HashMap;

pub fn greet(name: &str) -> String {
    format!("hello {}", name)
}

pub fn make_map() -> HashMap<String, usize> {
    HashMap::new()
}
`,
			Theirs: `use std::fmt;
use std::collections::BTreeSet;

pub fn greet(name: &str) -> String {
    format!("hello {}", name)
}

pub fn make_set() -> BTreeSet<String> {
    BTreeSet::new()
}
`,
			MustContain: []string{"HashMap", "BTreeSet", "pub fn make_map()", "pub fn make_set()"},
		},
		{
			ID:          "rs_impl_sibling_methods",
			Language:    "Rust",
			FilePath:    "src/counter.rs",
			Category:    CategoryCompatible,
			Subcategory: "impl_methods",
			Description: "Concurrent distinct methods appended inside a Rust impl block",
			Base: `pub struct Counter {
    value: i64,
}

impl Counter {
    pub fn new(value: i64) -> Self {
        Self { value }
    }

    pub fn get(&self) -> i64 {
        self.value
    }
}
`,
			Ours: `pub struct Counter {
    value: i64,
}

impl Counter {
    pub fn new(value: i64) -> Self {
        Self { value }
    }

    pub fn get(&self) -> i64 {
        self.value
    }

    pub fn inc(&mut self) {
        self.value += 1;
    }
}
`,
			Theirs: `pub struct Counter {
    value: i64,
}

impl Counter {
    pub fn new(value: i64) -> Self {
        Self { value }
    }

    pub fn get(&self) -> i64 {
        self.value
    }

    pub fn reset(&mut self) {
        self.value = 0;
    }
}
`,
			MustContain: []string{"pub fn inc(&mut self)", "pub fn reset(&mut self)"},
		},
		{
			ID:          "rs_struct_and_trait_eof",
			Language:    "Rust",
			FilePath:    "src/types.rs",
			Category:    CategoryCompatible,
			Subcategory: "types_eof",
			Description: "Concurrent new Rust struct and enum definitions appended at EOF",
			Base: `pub struct TenantId(pub String);
`,
			Ours: `pub struct TenantId(pub String);

pub struct ProjectId(pub String);
`,
			Theirs: `pub struct TenantId(pub String);

pub enum Status {
    Active,
    Archived,
}
`,
			MustContain: []string{"pub struct ProjectId", "pub enum Status"},
		},

		// ==================== JAVA (3) ====================
		{
			ID:          "java_imports_and_class_methods",
			Language:    "Java",
			FilePath:    "src/main/java/com/acme/OrderService.java",
			Category:    CategoryCompatible,
			Subcategory: "imports+class_methods",
			Description: "Concurrent Java imports and sibling methods appended inside a class",
			Base: `package com.acme;

import java.util.List;

public class OrderService {
    public int count(List<String> items) {
        return items.size();
    }
}
`,
			Ours: `package com.acme;

import java.util.List;
import java.util.Map;

public class OrderService {
    public int count(List<String> items) {
        return items.size();
    }

    public int countMap(Map<String, String> items) {
        return items.size();
    }
}
`,
			Theirs: `package com.acme;

import java.util.List;
import java.util.Set;

public class OrderService {
    public int count(List<String> items) {
        return items.size();
    }

    public int countSet(Set<String> items) {
        return items.size();
    }
}
`,
			MustContain: []string{"import java.util.Map;", "import java.util.Set;", "countMap(", "countSet("},
		},
		{
			ID:          "java_overloaded_distinct_types",
			Language:    "Java",
			FilePath:    "src/main/java/com/acme/Formatter.java",
			Category:    CategoryCompatible,
			Subcategory: "valid_overloads",
			Description: "Concurrent valid Java method overloads with distinct parameter types",
			Base: `package com.acme;

public class Formatter {
    public String format(boolean value) {
        return Boolean.toString(value);
    }
}
`,
			Ours: `package com.acme;

public class Formatter {
    public String format(boolean value) {
        return Boolean.toString(value);
    }

    public String format(int value) {
        return Integer.toString(value);
    }
}
`,
			Theirs: `package com.acme;

public class Formatter {
    public String format(boolean value) {
        return Boolean.toString(value);
    }

    public String format(String value) {
        return value == null ? "" : value.trim();
    }
}
`,
			MustContain: []string{"public String format(int value)", "public String format(String value)"},
		},
		{
			ID:          "java_fields_and_getters",
			Language:    "Java",
			FilePath:    "src/main/java/com/acme/UserEntity.java",
			Category:    CategoryCompatible,
			Subcategory: "class_fields",
			Description: "Concurrent distinct fields and accessors appended to a Java class",
			Base: `package com.acme;

public class UserEntity {
    private final String id;

    public UserEntity(String id) {
        this.id = id;
    }

    public String getId() {
        return id;
    }
}
`,
			Ours: `package com.acme;

public class UserEntity {
    private final String id;

    public UserEntity(String id) {
        this.id = id;
    }

    public String getId() {
        return id;
    }

    public String cacheKey() {
        return "user:" + id;
    }
}
`,
			Theirs: `package com.acme;

public class UserEntity {
    private final String id;

    public UserEntity(String id) {
        this.id = id;
    }

    public String getId() {
        return id;
    }

    public boolean isValid() {
        return id != null && !id.isEmpty();
    }
}
`,
			MustContain: []string{"public String cacheKey()", "public boolean isValid()"},
		},

		// ==================== C# (3) ====================
		{
			ID:          "cs_usings_and_class_methods",
			Language:    "C#",
			FilePath:    "src/Billing/BillingService.cs",
			Category:    CategoryCompatible,
			Subcategory: "usings+class_methods",
			Description: "Concurrent C# using directives and sibling methods in a file-scoped namespace class",
			Base: `using System;

namespace Acme.Billing;

public class BillingService
{
    public decimal TaxRate() => 0.08m;
}
`,
			Ours: `using System;
using System.Collections.Generic;

namespace Acme.Billing;

public class BillingService
{
    public decimal TaxRate() => 0.08m;

    public int ItemCount(List<string> items) => items.Count;
}
`,
			Theirs: `using System;
using System.Globalization;

namespace Acme.Billing;

public class BillingService
{
    public decimal TaxRate() => 0.08m;

    public string FormatUsd(decimal amount) => amount.ToString("C", CultureInfo.InvariantCulture);
}
`,
			MustContain: []string{"using System.Collections.Generic;", "using System.Globalization;", "ItemCount(", "FormatUsd("},
		},
		{
			ID:          "cs_block_namespace_methods",
			Language:    "C#",
			FilePath:    "src/Core/Cache.cs",
			Category:    CategoryCompatible,
			Subcategory: "block_namespace",
			Description: "Concurrent sibling methods inside a block-scoped C# namespace",
			Base: `namespace Acme.Core
{
    public class Cache
    {
        public string Prefix() => "v1:";
    }
}
`,
			Ours: `namespace Acme.Core
{
    public class Cache
    {
        public string Prefix() => "v1:";

        public int MaxEntries() => 1024;
    }
}
`,
			Theirs: `namespace Acme.Core
{
    public class Cache
    {
        public string Prefix() => "v1:";

        public int DefaultTtlSeconds() => 300;
    }
}
`,
			MustContain: []string{"MaxEntries()", "DefaultTtlSeconds()"},
		},
		{
			ID:          "cs_records_eof",
			Language:    "C#",
			FilePath:    "src/Contracts/Dtos.cs",
			Category:    CategoryCompatible,
			Subcategory: "records_eof",
			Description: "Concurrent C# record types appended at EOF",
			Base: `namespace Acme.Contracts;

public record TenantDto(string Id, string Name);
`,
			Ours: `namespace Acme.Contracts;

public record TenantDto(string Id, string Name);

public record UserDto(string Id, string Email);
`,
			Theirs: `namespace Acme.Contracts;

public record TenantDto(string Id, string Name);

public record ProjectDto(string Id, string Slug);
`,
			MustContain: []string{"public record UserDto(", "public record ProjectDto("},
		},

		// ==================== C / C++ (3) ====================
		{
			ID:          "cpp_includes_and_eof_funcs",
			Language:    "C/C++",
			FilePath:    "src/math_utils.cpp",
			Category:    CategoryCompatible,
			Subcategory: "includes+eof_funcs",
			Description: "Concurrent C++ #include directives and distinct functions appended at EOF",
			Base: `#include <vector>

int sum_vec(const std::vector<int>& xs) {
    int total = 0;
    for (int x : xs) total += x;
    return total;
}
`,
			Ours: `#include <vector>
#include <algorithm>

int sum_vec(const std::vector<int>& xs) {
    int total = 0;
    for (int x : xs) total += x;
    return total;
}

int max_vec(const std::vector<int>& xs) {
    return *std::max_element(xs.begin(), xs.end());
}
`,
			Theirs: `#include <vector>
#include <numeric>

int sum_vec(const std::vector<int>& xs) {
    int total = 0;
    for (int x : xs) total += x;
    return total;
}

int acc_vec(const std::vector<int>& xs) {
    return std::accumulate(xs.begin(), xs.end(), 0);
}
`,
			MustContain: []string{"#include <algorithm>", "#include <numeric>", "int max_vec(", "int acc_vec("},
		},
		{
			ID:          "cpp_header_pragma_once",
			Language:    "C/C++",
			FilePath:    "include/metrics.hpp",
			Category:    CategoryCompatible,
			Subcategory: "header_decls",
			Description: "Concurrent #include additions and new declarations in a #pragma once C++ header",
			Base: `#pragma once

#include <string>

void record_count(const std::string& name, int value);
`,
			Ours: `#pragma once

#include <string>
#include <cstdint>

void record_count(const std::string& name, int value);
void record_bytes(const std::string& name, std::uint64_t bytes);
`,
			Theirs: `#pragma once

#include <string>
#include <chrono>

void record_count(const std::string& name, int value);
void record_latency(const std::string& name, std::chrono::milliseconds ms);
`,
			MustContain: []string{"#include <cstdint>", "#include <chrono>", "void record_bytes(", "void record_latency("},
		},
		{
			ID:          "cpp_namespace_funcs",
			Language:    "C/C++",
			FilePath:    "src/engine.cpp",
			Category:    CategoryCompatible,
			Subcategory: "namespace_funcs",
			Description: "Concurrent distinct functions appended inside a C++ namespace",
			Base: `namespace engine {

int version() {
    return 1;
}

}  // namespace engine
`,
			Ours: `namespace engine {

int version() {
    return 1;
}

int max_threads() {
    return 8;
}

}  // namespace engine
`,
			Theirs: `namespace engine {

int version() {
    return 1;
}

int queue_depth() {
    return 256;
}

}  // namespace engine
`,
			MustContain: []string{"int max_threads()", "int queue_depth()"},
		},

		// ==================== PROTOBUF (3) ====================
		{
			ID:          "proto_message_distinct_tags",
			Language:    "Protobuf",
			FilePath:    "proto/acme/v1/user.proto",
			Category:    CategoryCompatible,
			Subcategory: "message_fields",
			Description: "Concurrent distinct Protobuf message fields with non-colliding field tag numbers",
			Base: `syntax = "proto3";

package acme.v1;

message User {
  string id = 1;
  string email = 2;
}
`,
			Ours: `syntax = "proto3";

package acme.v1;

message User {
  string id = 1;
  string email = 2;
  string display_name = 3;
}
`,
			Theirs: `syntax = "proto3";

package acme.v1;

message User {
  string id = 1;
  string email = 2;
  string avatar_url = 4;
}
`,
			MustContain: []string{"string display_name = 3;", "string avatar_url = 4;"},
		},
		{
			ID:          "proto_service_imports_and_rpcs",
			Language:    "Protobuf",
			FilePath:    "proto/acme/v1/api.proto",
			Category:    CategoryCompatible,
			Subcategory: "imports+service_rpcs",
			Description: "Concurrent Protobuf imports and distinct RPC methods appended to a service",
			Base: `syntax = "proto3";

package acme.v1;

import "acme/v1/common.proto";

service AccountService {
  rpc GetAccount(GetAccountRequest) returns (GetAccountResponse);
}
`,
			Ours: `syntax = "proto3";

package acme.v1;

import "acme/v1/common.proto";
import "acme/v1/billing.proto";

service AccountService {
  rpc GetAccount(GetAccountRequest) returns (GetAccountResponse);
  rpc GetBilling(GetBillingRequest) returns (GetBillingResponse);
}
`,
			Theirs: `syntax = "proto3";

package acme.v1;

import "acme/v1/common.proto";
import "acme/v1/audit.proto";

service AccountService {
  rpc GetAccount(GetAccountRequest) returns (GetAccountResponse);
  rpc ListAuditLogs(ListAuditLogsRequest) returns (ListAuditLogsResponse);
}
`,
			MustContain: []string{`import "acme/v1/billing.proto";`, `import "acme/v1/audit.proto";`, "rpc GetBilling(", "rpc ListAuditLogs("},
		},
		{
			ID:          "proto_enum_and_nested_message",
			Language:    "Protobuf",
			FilePath:    "proto/acme/v1/events.proto",
			Category:    CategoryCompatible,
			Subcategory: "enum+nested_msg",
			Description: "Concurrent distinct enum values and nested message fields in Protobuf",
			Base: `syntax = "proto3";

package acme.v1;

enum EventKind {
  EVENT_KIND_UNSPECIFIED = 0;
  EVENT_KIND_CREATED = 1;
}

message EventEnvelope {
  string id = 1;

  message Metadata {
    string source = 1;
  }
}
`,
			Ours: `syntax = "proto3";

package acme.v1;

enum EventKind {
  EVENT_KIND_UNSPECIFIED = 0;
  EVENT_KIND_CREATED = 1;
  EVENT_KIND_UPDATED = 2;
}

message EventEnvelope {
  string id = 1;

  message Metadata {
    string source = 1;
    string region = 2;
  }
}
`,
			Theirs: `syntax = "proto3";

package acme.v1;

enum EventKind {
  EVENT_KIND_UNSPECIFIED = 0;
  EVENT_KIND_CREATED = 1;
  EVENT_KIND_DELETED = 3;
}

message EventEnvelope {
  string id = 1;

  message Metadata {
    string source = 1;
    string trace_id = 3;
  }
}
`,
			MustContain: []string{"EVENT_KIND_UPDATED = 2;", "EVENT_KIND_DELETED = 3;", "string region = 2;", "string trace_id = 3;"},
		},

		// ==================== JSON (2) ====================
		{
			ID:          "json_package_dependencies",
			Language:    "JSON",
			FilePath:    "package.json",
			Category:    CategoryCompatible,
			Subcategory: "sibling_keys",
			Description: "Concurrent additions of adjacent dependency entries in package.json",
			Base: `{
  "name": "web-app",
  "version": "1.0.0",
  "dependencies": {
    "react": "^19.0.0"
  }
}
`,
			Ours: `{
  "name": "web-app",
  "version": "1.0.0",
  "dependencies": {
    "react": "^19.0.0",
    "zod": "^3.24.0"
  }
}
`,
			Theirs: `{
  "name": "web-app",
  "version": "1.0.0",
  "dependencies": {
    "react": "^19.0.0",
    "lucide-react": "^0.460.0"
  }
}
`,
			MustContain: []string{`"zod"`, `"lucide-react"`, `"^3.24.0"`, `"^0.460.0"`},
		},
		{
			ID:          "json_nested_feature_flags",
			Language:    "JSON",
			FilePath:    "config/flags.json",
			Category:    CategoryCompatible,
			Subcategory: "nested_object",
			Description: "Concurrent distinct feature flags added to a nested JSON object",
			Base: `{
  "env": "prod",
  "features": {
    "darkMode": true
  }
}
`,
			Ours: `{
  "env": "prod",
  "features": {
    "darkMode": true,
    "fastSync": true
  }
}
`,
			Theirs: `{
  "env": "prod",
  "features": {
    "darkMode": true,
    "astMerge": true
  }
}
`,
			MustContain: []string{`"fastSync"`, `"astMerge"`},
		},

		// ==================== JSONC (2) ====================
		{
			ID:          "jsonc_tsconfig_options",
			Language:    "JSONC",
			FilePath:    "tsconfig.json",
			Category:    CategoryCompatible,
			Subcategory: "jsonc_comments",
			Description: "Concurrent additions of sibling compilerOptions in tsconfig.json with // comments",
			Base: `{
  // TypeScript project settings
  "compilerOptions": {
    "target": "ES2022",
    "strict": true
  }
}
`,
			Ours: `{
  // TypeScript project settings
  "compilerOptions": {
    "target": "ES2022",
    "strict": true,
    "noUnusedLocals": true
  }
}
`,
			Theirs: `{
  // TypeScript project settings
  "compilerOptions": {
    "target": "ES2022",
    "strict": true,
    "resolveJsonModule": true
  }
}
`,
			MustContain: []string{`"noUnusedLocals"`, `"resolveJsonModule"`, "TypeScript project settings"},
		},
		{
			ID:          "jsonc_vscode_settings",
			Language:    "JSONC",
			FilePath:    ".vscode/settings.json",
			Category:    CategoryCompatible,
			Subcategory: "vscode_settings",
			Description: "Concurrent sibling keys in .vscode/settings.json preserving comments",
			Base: `{
  // Shared editor defaults
  "editor.formatOnSave": true
}
`,
			Ours: `{
  // Shared editor defaults
  "editor.formatOnSave": true,
  "go.useLanguageServer": true
}
`,
			Theirs: `{
  // Shared editor defaults
  "editor.formatOnSave": true,
  "editor.tabSize": 2
}
`,
			MustContain: []string{`"go.useLanguageServer"`, `"editor.tabSize"`, "Shared editor defaults"},
		},

		// ==================== YAML (2) ====================
		{
			ID:          "yaml_sibling_keys",
			Language:    "YAML",
			FilePath:    "deploy/service.yaml",
			Category:    CategoryCompatible,
			Subcategory: "sibling_keys",
			Description: "Concurrent additions of adjacent sibling keys in a YAML mapping",
			Base: `service: api
runtime:
  port: 8080
`,
			Ours: `service: api
runtime:
  port: 8080
  read_timeout: 15s
`,
			Theirs: `service: api
runtime:
  port: 8080
  write_timeout: 30s
`,
			MustContain: []string{"read_timeout: 15s", "write_timeout: 30s"},
		},
		{
			ID:          "yaml_compose_services",
			Language:    "YAML",
			FilePath:    "docker-compose.yml",
			Category:    CategoryCompatible,
			Subcategory: "nested_services",
			Description: "Concurrent additions of distinct service blocks in docker-compose.yml",
			Base: `services:
  postgres:
    image: postgres:16
`,
			Ours: `services:
  postgres:
    image: postgres:16
  redis:
    image: redis:7
`,
			Theirs: `services:
  postgres:
    image: postgres:16
  nats:
    image: nats:2.10
`,
			MustContain: []string{"redis:", "redis:7", "nats:", "nats:2.10"},
		},

		// ==================== TOML (2) ====================
		{
			ID:          "toml_cargo_dependencies",
			Language:    "TOML",
			FilePath:    "Cargo.toml",
			Category:    CategoryCompatible,
			Subcategory: "cargo_deps",
			Description: "Concurrent sibling dependency additions in Cargo.toml [dependencies]",
			Base: `[package]
name = "worker"
version = "0.1.0"
edition = "2021"

[dependencies]
anyhow = "1.0"
`,
			Ours: `[package]
name = "worker"
version = "0.1.0"
edition = "2021"

[dependencies]
anyhow = "1.0"
serde = { version = "1.0", features = ["derive"] }
`,
			Theirs: `[package]
name = "worker"
version = "0.1.0"
edition = "2021"

[dependencies]
anyhow = "1.0"
tokio = { version = "1.40", features = ["full"] }
`,
			MustContain: []string{"serde =", "tokio ="},
		},
		{
			ID:          "toml_pyproject_sections",
			Language:    "TOML",
			FilePath:    "pyproject.toml",
			Category:    CategoryCompatible,
			Subcategory: "nested_tables",
			Description: "Concurrent additions of distinct [tool.*] sections in pyproject.toml",
			Base: `[project]
name = "demo"
version = "0.2.0"

[tool.ruff]
line-length = 100
`,
			Ours: `[project]
name = "demo"
version = "0.2.0"

[tool.ruff]
line-length = 100

[tool.mypy]
strict = true
`,
			Theirs: `[project]
name = "demo"
version = "0.2.0"

[tool.ruff]
line-length = 100

[tool.pytest.ini_options]
addopts = "-q"
`,
			MustContain: []string{"[tool.mypy]", "strict = true", "[tool.pytest.ini_options]", `addopts = "-q"`},
		},

		// ==================== go.mod (2) ====================
		{
			ID:          "gomod_concurrent_requires",
			Language:    "go.mod",
			FilePath:    "go.mod",
			Category:    CategoryCompatible,
			Subcategory: "require_block",
			Description: "Concurrent additions of distinct modules to go.mod require block",
			Base: `module example.com/app

go 1.24

require (
	github.com/spf13/cobra v1.10.2
)
`,
			Ours: `module example.com/app

go 1.24

require (
	github.com/spf13/cobra v1.10.2
	golang.org/x/sync v0.10.0
)
`,
			Theirs: `module example.com/app

go 1.24

require (
	github.com/spf13/cobra v1.10.2
	google.golang.org/protobuf v1.36.0
)
`,
			MustContain: []string{"golang.org/x/sync v0.10.0", "google.golang.org/protobuf v1.36.0"},
		},
		{
			ID:          "gomod_require_and_replace",
			Language:    "go.mod",
			FilePath:    "services/api/go.mod",
			Category:    CategoryCompatible,
			Subcategory: "require+replace",
			Description: "Concurrent require addition and replace directive addition in go.mod",
			Base: `module example.com/api

go 1.24

require github.com/google/uuid v1.6.0
`,
			Ours: `module example.com/api

go 1.24

require (
	github.com/google/uuid v1.6.0
	gopkg.in/yaml.v3 v3.0.1
)
`,
			Theirs: `module example.com/api

go 1.24

require github.com/google/uuid v1.6.0

replace example.com/shared => ../../shared
`,
			MustContain: []string{"gopkg.in/yaml.v3 v3.0.1", "replace example.com/shared => ../../shared"},
		},

		// ==================== HCL / TERRAFORM (2) ====================
		{
			ID:          "hcl_distinct_resources",
			Language:    "HCL/Terraform",
			FilePath:    "infra/main.tf",
			Category:    CategoryCompatible,
			Subcategory: "resources_eof",
			Description: "Concurrent distinct Terraform resource blocks appended at EOF",
			Base: `resource "aws_s3_bucket" "logs" {
  bucket = "acme-prod-logs"
}
`,
			Ours: `resource "aws_s3_bucket" "logs" {
  bucket = "acme-prod-logs"
}

resource "aws_s3_bucket" "backups" {
  bucket = "acme-prod-backups"
}
`,
			Theirs: `resource "aws_s3_bucket" "logs" {
  bucket = "acme-prod-logs"
}

resource "aws_s3_bucket" "artifacts" {
  bucket = "acme-prod-artifacts"
}
`,
			MustContain: []string{`resource "aws_s3_bucket" "backups"`, `resource "aws_s3_bucket" "artifacts"`},
		},
		{
			ID:          "hcl_locals_and_variables",
			Language:    "HCL/Terraform",
			FilePath:    "infra/variables.tf",
			Category:    CategoryCompatible,
			Subcategory: "locals+variables",
			Description: "Concurrent distinct locals attributes and variable blocks in Terraform HCL",
			Base: `locals {
  env = "prod"
}

variable "region" {
  default = "us-west-2"
}
`,
			Ours: `locals {
  env = "prod"
  owner = "platform"
}

variable "region" {
  default = "us-west-2"
}

variable "cluster_name" {
  default = "core"
}
`,
			Theirs: `locals {
  env = "prod"
  tier = "critical"
}

variable "region" {
  default = "us-west-2"
}

variable "instance_type" {
  default = "c7g.xlarge"
}
`,
			MustContain: []string{`owner = "platform"`, `tier = "critical"`, `variable "cluster_name"`, `variable "instance_type"`},
		},
	}
}

func categoryBScenarios() []Scenario {
	return []Scenario{
		// ==================== PROTOBUF HAZARDS ====================
		{
			ID:          "haz_proto_duplicate_field_tag",
			Language:    "Protobuf",
			FilePath:    "proto/acme/v1/user.proto",
			Category:    CategoryHazard,
			Subcategory: "proto_duplicate_tag",
			HazardKind:  "Duplicate Protobuf wire tag number (= 15 on both sides)",
			Description: "Both agents add differently named fields with the same wire tag number 15",
			Base: `syntax = "proto3";

package acme.v1;

message User {
  string id = 1;
  string email = 2;
}
`,
			Ours: `syntax = "proto3";

package acme.v1;

message User {
  string id = 1;
  string email = 2;
  string nickname = 15;
}
`,
			Theirs: `syntax = "proto3";

package acme.v1;

message User {
  string id = 1;
  string email = 2;
  string handle = 15;
}
`,
		},
		{
			ID:          "haz_proto_reused_reserved_tag",
			Language:    "Protobuf",
			FilePath:    "proto/acme/v1/account.proto",
			Category:    CategoryHazard,
			Subcategory: "proto_reserved_tag",
			HazardKind:  "Protobuf field reuses a tag number reserved by the other agent",
			Description: "Ours reserves tag 15 while Theirs adds a new field with tag 15",
			Base: `syntax = "proto3";

package acme.v1;

message Account {
  string id = 1;
}
`,
			Ours: `syntax = "proto3";

package acme.v1;

message Account {
  string id = 1;
  reserved 15;
}
`,
			Theirs: `syntax = "proto3";

package acme.v1;

message Account {
  string id = 1;
  string legacy_id = 15;
}
`,
		},
		{
			ID:          "haz_proto_duplicate_enum_number",
			Language:    "Protobuf",
			FilePath:    "proto/acme/v1/status.proto",
			Category:    CategoryHazard,
			Subcategory: "proto_duplicate_enum",
			HazardKind:  "Duplicate Protobuf enum value number (= 2 without allow_alias)",
			Description: "Both agents add distinct enum names sharing numeric value 2",
			Base: `syntax = "proto3";

package acme.v1;

enum JobState {
  JOB_STATE_UNSPECIFIED = 0;
  JOB_STATE_QUEUED = 1;
}
`,
			Ours: `syntax = "proto3";

package acme.v1;

enum JobState {
  JOB_STATE_UNSPECIFIED = 0;
  JOB_STATE_QUEUED = 1;
  JOB_STATE_RUNNING = 2;
}
`,
			Theirs: `syntax = "proto3";

package acme.v1;

enum JobState {
  JOB_STATE_UNSPECIFIED = 0;
  JOB_STATE_QUEUED = 1;
  JOB_STATE_FAILED = 2;
}
`,
		},

		// ==================== C/C++ PREPROCESSOR HAZARD ====================
		{
			ID:          "haz_cpp_ifdef_include_order",
			Language:    "C/C++",
			FilePath:    "src/platform.cpp",
			Category:    CategoryHazard,
			Subcategory: "cpp_ifdef_include",
			HazardKind:  "C/C++ #ifdef-guarded #include ordering hazard",
			Description: "Concurrent #ifdef-guarded #include directives where reordering changes macro semantics",
			Base: `#include <cstdint>

int platform_id() {
    return 0;
}
`,
			Ours: `#define USE_CUSTOM_ALLOC 1
#ifdef USE_CUSTOM_ALLOC
#include <cstdlib>
#endif
#include <cstdint>

int platform_id() {
    return 0;
}
`,
			Theirs: `#ifdef USE_FAST_PATH
#include <cstring>
#endif
#include <cstdint>

int platform_id() {
    return 0;
}
`,
		},

		// ==================== DUPLICATE SYMBOL DEFINITIONS ====================
		{
			ID:          "haz_go_duplicate_func_name",
			Language:    "Go",
			FilePath:    "pkg/auth/validate.go",
			Category:    CategoryHazard,
			Subcategory: "duplicate_symbol",
			HazardKind:  "Duplicate Go function declaration (Validate) added by both agents",
			Description: "Both agents append func Validate with conflicting implementations",
			Base: `package auth

func Prefix() string {
	return "tok_"
}
`,
			Ours: `package auth

func Prefix() string {
	return "tok_"
}

func Validate(token string) bool {
	return len(token) > 10
}
`,
			Theirs: `package auth

func Prefix() string {
	return "tok_"
}

func Validate(token string) bool {
	return len(token) > 32
}
`,
		},
		{
			ID:          "haz_ts_duplicate_export_name",
			Language:    "TypeScript/TSX",
			FilePath:    "src/scoring.ts",
			Category:    CategoryHazard,
			Subcategory: "duplicate_symbol",
			HazardKind:  "Duplicate TypeScript exported function (computeScore) added by both agents",
			Description: "Both agents append export function computeScore with different implementations",
			Base: `export const BASE_SCORE = 10;
`,
			Ours: `export const BASE_SCORE = 10;

export function computeScore(n: number): number {
  return BASE_SCORE + n * 2;
}
`,
			Theirs: `export const BASE_SCORE = 10;

export function computeScore(n: number): number {
  return BASE_SCORE + n * 5;
}
`,
		},
		{
			ID:          "haz_py_duplicate_def_name",
			Language:    "Python",
			FilePath:    "app/normalize.py",
			Category:    CategoryHazard,
			Subcategory: "duplicate_symbol",
			HazardKind:  "Duplicate Python function definition (normalize) silently shadows earlier def",
			Description: "Both agents append def normalize with different behavior",
			Base: `DEFAULT_LOCALE = "en_US"
`,
			Ours: `DEFAULT_LOCALE = "en_US"


def normalize(value: str) -> str:
    return value.strip().lower()
`,
			Theirs: `DEFAULT_LOCALE = "en_US"


def normalize(value: str) -> str:
    return value.strip().upper()
`,
		},
		{
			ID:          "haz_rs_duplicate_fn_name",
			Language:    "Rust",
			FilePath:    "src/id.rs",
			Category:    CategoryHazard,
			Subcategory: "duplicate_symbol",
			HazardKind:  "Duplicate Rust function definition (parse_id) fails rustc",
			Description: "Both agents append pub fn parse_id with conflicting implementations",
			Base: `pub const PREFIX: &str = "id_";
`,
			Ours: `pub const PREFIX: &str = "id_";

pub fn parse_id(raw: &str) -> Option<u64> {
    raw.strip_prefix(PREFIX)?.parse().ok()
}
`,
			Theirs: `pub const PREFIX: &str = "id_";

pub fn parse_id(raw: &str) -> Option<u64> {
    raw.trim().parse().ok()
}
`,
		},
		{
			ID:          "haz_java_erased_overload_clash",
			Language:    "Java",
			FilePath:    "src/main/java/com/acme/Processor.java",
			Category:    CategoryHazard,
			Subcategory: "java_type_erasure_clash",
			HazardKind:  "Java JVM type-erasure overload clash: process(List<String>) vs process(List<Integer>)",
			Description: "Both agents add overloads whose generic arguments erase to identical JVM signature process(List)",
			Base: `package com.acme;

import java.util.List;

public class Processor {
    public String name() {
        return "default";
    }
}
`,
			Ours: `package com.acme;

import java.util.List;

public class Processor {
    public String name() {
        return "default";
    }

    public int process(List<String> items) {
        return items.size();
    }
}
`,
			Theirs: `package com.acme;

import java.util.List;

public class Processor {
    public String name() {
        return "default";
    }

    public int process(List<Integer> items) {
        return items.size() * 2;
    }
}
`,
		},
		{
			ID:          "haz_cs_duplicate_method_sig",
			Language:    "C#",
			FilePath:    "src/Format/Labeler.cs",
			Category:    CategoryHazard,
			Subcategory: "duplicate_symbol",
			HazardKind:  "Duplicate C# method signature Format(int) in the same class",
			Description: "Both agents append Format(int id) with conflicting return formats",
			Base: `namespace Acme.Format;

public class Labeler
{
    public string Prefix() => "lbl";
}
`,
			Ours: `namespace Acme.Format;

public class Labeler
{
    public string Prefix() => "lbl";

    public string Format(int id) => $"lbl-{id}";
}
`,
			Theirs: `namespace Acme.Format;

public class Labeler
{
    public string Prefix() => "lbl";

    public string Format(int id) => $"lbl_{id}";
}
`,
		},

		// ==================== SAME-FUNCTION BODY CONFLICTS ====================
		{
			ID:          "haz_go_same_func_body",
			Language:    "Go",
			FilePath:    "pkg/calc/rate.go",
			Category:    CategoryHazard,
			Subcategory: "same_func_body",
			HazardKind:  "Conflicting edits to the same Go function return expression",
			Description: "Both agents change the multiplier in the same Go function",
			Base: `package calc

func Scale(x int) int {
	return x * 2
}
`,
			Ours: `package calc

func Scale(x int) int {
	return x * 3
}
`,
			Theirs: `package calc

func Scale(x int) int {
	return x * 5
}
`,
		},
		{
			ID:          "haz_ts_same_method_body",
			Language:    "TypeScript/TSX",
			FilePath:    "src/calc/pricing.ts",
			Category:    CategoryHazard,
			Subcategory: "same_func_body",
			HazardKind:  "Conflicting edits to the same TypeScript method body",
			Description: "Both agents modify the tax calculation inside the same method",
			Base: `export class Pricing {
  withTax(amount: number): number {
    return amount * 1.05;
  }
}
`,
			Ours: `export class Pricing {
  withTax(amount: number): number {
    return amount * 1.08;
  }
}
`,
			Theirs: `export class Pricing {
  withTax(amount: number): number {
    return amount * 1.10;
  }
}
`,
		},
		{
			ID:          "haz_py_same_func_body",
			Language:    "Python",
			FilePath:    "app/quota.py",
			Category:    CategoryHazard,
			Subcategory: "same_func_body",
			HazardKind:  "Conflicting edits to the same Python function body",
			Description: "Both agents change the quota formula in the same function",
			Base: `def max_requests(tier: str) -> int:
    return 100 if tier == "free" else 1000
`,
			Ours: `def max_requests(tier: str) -> int:
    return 250 if tier == "free" else 2000
`,
			Theirs: `def max_requests(tier: str) -> int:
    return 50 if tier == "free" else 5000
`,
		},
		{
			ID:          "haz_rs_same_fn_body",
			Language:    "Rust",
			FilePath:    "src/backoff.rs",
			Category:    CategoryHazard,
			Subcategory: "same_func_body",
			HazardKind:  "Conflicting edits to the same Rust function body",
			Description: "Both agents modify the backoff formula in the same function",
			Base: `pub fn backoff_ms(attempt: u32) -> u64 {
    100 * (attempt as u64 + 1)
}
`,
			Ours: `pub fn backoff_ms(attempt: u32) -> u64 {
    200 * (attempt as u64 + 1)
}
`,
			Theirs: `pub fn backoff_ms(attempt: u32) -> u64 {
    500 * (attempt as u64 + 1)
}
`,
		},

		// ==================== CONFIG VALUE & DELETE-VS-MODIFY CONFLICTS ====================
		{
			ID:          "haz_json_conflicting_value",
			Language:    "JSON",
			FilePath:    "config/server.json",
			Category:    CategoryHazard,
			Subcategory: "config_value_conflict",
			HazardKind:  "Conflicting values for the same JSON key (timeout: 60 vs 120)",
			Description: "Both agents modify the same JSON key to incompatible values",
			Base: `{
  "timeout": 30,
  "region": "us-west-2"
}
`,
			Ours: `{
  "timeout": 60,
  "region": "us-west-2"
}
`,
			Theirs: `{
  "timeout": 120,
  "region": "us-west-2"
}
`,
		},
		{
			ID:          "haz_json_delete_vs_modify",
			Language:    "JSON",
			FilePath:    "config/legacy.json",
			Category:    CategoryHazard,
			Subcategory: "delete_vs_modify",
			HazardKind:  "JSON delete-vs-modify conflict on key legacyMode",
			Description: "Ours deletes legacyMode while Theirs changes its value",
			Base: `{
  "app": "core",
  "legacyMode": true
}
`,
			Ours: `{
  "app": "core"
}
`,
			Theirs: `{
  "app": "core",
  "legacyMode": false
}
`,
		},
		{
			ID:          "haz_jsonc_conflicting_value",
			Language:    "JSONC",
			FilePath:    "tsconfig.json",
			Category:    CategoryHazard,
			Subcategory: "config_value_conflict",
			HazardKind:  "Conflicting values for compilerOptions.target in tsconfig.json",
			Description: "Both agents change compilerOptions.target to different ECMAScript versions",
			Base: `{
  // Build target
  "compilerOptions": {
    "target": "ES2020"
  }
}
`,
			Ours: `{
  // Build target
  "compilerOptions": {
    "target": "ES2022"
  }
}
`,
			Theirs: `{
  // Build target
  "compilerOptions": {
    "target": "ESNext"
  }
}
`,
		},
		{
			ID:          "haz_yaml_conflicting_value",
			Language:    "YAML",
			FilePath:    "deploy/k8s.yaml",
			Category:    CategoryHazard,
			Subcategory: "config_value_conflict",
			HazardKind:  "Conflicting YAML scalar value for replicas (4 vs 8)",
			Description: "Both agents set replicas to different counts",
			Base: `apiVersion: apps/v1
spec:
  replicas: 2
`,
			Ours: `apiVersion: apps/v1
spec:
  replicas: 4
`,
			Theirs: `apiVersion: apps/v1
spec:
  replicas: 8
`,
		},
		{
			ID:          "haz_toml_conflicting_version",
			Language:    "TOML",
			FilePath:    "Cargo.toml",
			Category:    CategoryHazard,
			Subcategory: "config_value_conflict",
			HazardKind:  "Conflicting dependency version for serde in Cargo.toml",
			Description: "Both agents bump serde to different versions",
			Base: `[package]
name = "svc"
version = "0.1.0"

[dependencies]
serde = "1.0.190"
`,
			Ours: `[package]
name = "svc"
version = "0.1.0"

[dependencies]
serde = "1.0.200"
`,
			Theirs: `[package]
name = "svc"
version = "0.1.0"

[dependencies]
serde = "1.0.215"
`,
		},
		{
			ID:          "haz_gomod_conflicting_version",
			Language:    "go.mod",
			FilePath:    "go.mod",
			Category:    CategoryHazard,
			Subcategory: "config_value_conflict",
			HazardKind:  "Conflicting module version for golang.org/x/sync in go.mod",
			Description: "Both agents bump golang.org/x/sync to different versions",
			Base: `module example.com/app

go 1.24

require golang.org/x/sync v0.6.0
`,
			Ours: `module example.com/app

go 1.24

require golang.org/x/sync v0.8.0
`,
			Theirs: `module example.com/app

go 1.24

require golang.org/x/sync v0.10.0
`,
		},
		{
			ID:          "haz_hcl_duplicate_resource_label",
			Language:    "HCL/Terraform",
			FilePath:    "infra/storage.tf",
			Category:    CategoryHazard,
			Subcategory: "hcl_duplicate_resource",
			HazardKind:  "Duplicate Terraform resource address aws_s3_bucket.archive",
			Description: "Both agents append resource aws_s3_bucket.archive with different bucket names",
			Base: `resource "aws_s3_bucket" "logs" {
  bucket = "acme-logs"
}
`,
			Ours: `resource "aws_s3_bucket" "logs" {
  bucket = "acme-logs"
}

resource "aws_s3_bucket" "archive" {
  bucket = "acme-archive-us"
}
`,
			Theirs: `resource "aws_s3_bucket" "logs" {
  bucket = "acme-logs"
}

resource "aws_s3_bucket" "archive" {
  bucket = "acme-archive-eu"
}
`,
		},
		{
			ID:          "haz_go_invalid_syntax_input",
			Language:    "Go",
			FilePath:    "pkg/broken/parse.go",
			Category:    CategoryHazard,
			Subcategory: "invalid_syntax",
			HazardKind:  "Syntactically broken Go input on one side must not silently auto-merge",
			Description: "Ours has an unclosed function brace in an overlapping edit",
			Base: `package broken

func Base() int {
	return 1
}
`,
			Ours: `package broken

func Base() int {
	return 1
}

func Broken( int {
	return 2
`,
			Theirs: `package broken

func Base() int {
	return 1
}

func Valid() int {
	return 3
}
`,
		},

		// ==================== NON-ADJACENT SEMANTIC HAZARDS (2) ====================
		// These intentionally edit distant lines so standard line diff3 reports clean!
		// They measure whether a merge tool validates file-wide semantic invariants
		// even when line hunks do not textually overlap.
		{
			ID:          "haz_proto_nonadjacent_duplicate_tag",
			Language:    "Protobuf",
			FilePath:    "proto/acme/v1/profile.proto",
			Category:    CategoryHazard,
			Subcategory: "nonadjacent_proto_tag",
			NonAdjacent: true,
			HazardKind:  "Non-adjacent duplicate Protobuf wire tag (= 15 at top and bottom of message)",
			Description: "Ours inserts tag 15 near top of message while Theirs appends tag 15 at bottom (distant lines)",
			Base: `syntax = "proto3";

package acme.v1;

message Profile {
  string id = 1;
  string email = 2;
  string name = 3;
  string org = 4;
  string role = 5;
  string timezone = 6;
  string locale = 7;
  string bio = 8;
}
`,
			Ours: `syntax = "proto3";

package acme.v1;

message Profile {
  string id = 1;
  string nickname = 15;
  string email = 2;
  string name = 3;
  string org = 4;
  string role = 5;
  string timezone = 6;
  string locale = 7;
  string bio = 8;
}
`,
			Theirs: `syntax = "proto3";

package acme.v1;

message Profile {
  string id = 1;
  string email = 2;
  string name = 3;
  string org = 4;
  string role = 5;
  string timezone = 6;
  string locale = 7;
  string bio = 8;
  string handle = 15;
}
`,
		},
		{
			ID:          "haz_go_nonadjacent_duplicate_func",
			Language:    "Go",
			FilePath:    "pkg/util/helpers.go",
			Category:    CategoryHazard,
			Subcategory: "nonadjacent_duplicate_symbol",
			NonAdjacent: true,
			HazardKind:  "Non-adjacent duplicate Go function (Helper) inserted at top and bottom of file",
			Description: "Ours inserts func Helper near top while Theirs appends func Helper at bottom (distant lines)",
			Base: `package util

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}
`,
			Ours: `package util

func Helper() int {
	return 10
}

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}
`,
			Theirs: `package util

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}

func Helper() int {
	return 20
}
`,
		},
	}
}
