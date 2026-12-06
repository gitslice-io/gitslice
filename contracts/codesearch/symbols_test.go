package codesearch

import (
	"testing"
)

func findSym(t *testing.T, syms []Symbol, name string) Symbol {
	t.Helper()
	for _, s := range syms {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("symbol %q not found in %+v", name, syms)
	return Symbol{}
}

func TestExtractGoSymbols(t *testing.T) {
	src := []byte(`package sample

const (
	DefaultLimit = 50
	_ = 1
)

type UserID string

type Alias = int

type Box[T any] struct {
	Value T
}

type Reader interface {
	Read(p []byte) (int, error)
}

func NewBox[T any](v T) *Box[T] {
	return &Box[T]{Value: v}
}

func (b *Box[T]) Get() T {
	return b.Value
}
`)
	syms := ExtractSymbols("/acme/sample.go", src)

	if s := findSym(t, syms, "DefaultLimit"); s.Kind != KindConst || s.Line != 4 {
		t.Fatalf("DefaultLimit = %+v", s)
	}
	for _, s := range syms {
		if s.Name == "_" {
			t.Fatalf("blank identifier should be skipped: %+v", s)
		}
	}
	if s := findSym(t, syms, "UserID"); s.Kind != KindType || s.Line != 8 || s.Signature != "type UserID string" {
		t.Fatalf("UserID = %+v", s)
	}
	if s := findSym(t, syms, "Alias"); s.Kind != KindType || s.Signature != "type Alias = int" {
		t.Fatalf("Alias = %+v", s)
	}
	if s := findSym(t, syms, "Box"); s.Kind != KindStruct || s.Line != 12 || s.Signature != "type Box[T any] struct" {
		t.Fatalf("Box = %+v", s)
	}
	if s := findSym(t, syms, "Reader"); s.Kind != KindInterface || s.Line != 16 || s.Signature != "type Reader interface" {
		t.Fatalf("Reader = %+v", s)
	}
	if s := findSym(t, syms, "NewBox"); s.Kind != KindFunction || s.Line != 20 {
		t.Fatalf("NewBox = %+v", s)
	}
	if s := findSym(t, syms, "Get"); s.Kind != KindMethod || s.Line != 24 || s.Receiver != "*Box[T]" {
		t.Fatalf("Get = %+v", s)
	}
}

func TestExtractTSJSSymbols(t *testing.T) {
	src := []byte(`// function CommentedOut() {}
/*
export class IgnoredClass {}
*/
export interface User {
  id: string;
}

export type Role = "admin" | "member";

export enum Status {
  Active,
}

export const API_VERSION = "v1";

export const fetchUser = async (id: string): Promise<User> => {
  return { id };
};

export async function renderPage(id: string) {
  return fetchUser(id);
}

export class UserService {
  async load(id: string): Promise<User> {
    if (id === "") {
      throw new Error("empty");
    }
    return fetchUser(id);
  }
}
`)
	syms := ExtractSymbols("/acme/web/user.ts", src)

	for _, s := range syms {
		if s.Name == "CommentedOut" || s.Name == "IgnoredClass" || s.Name == "if" {
			t.Fatalf("unexpected symbol extracted: %+v", s)
		}
	}
	if s := findSym(t, syms, "User"); s.Kind != KindInterface || s.Line != 5 {
		t.Fatalf("User = %+v", s)
	}
	if s := findSym(t, syms, "Role"); s.Kind != KindType || s.Line != 9 {
		t.Fatalf("Role = %+v", s)
	}
	if s := findSym(t, syms, "Status"); s.Kind != KindType || s.Line != 11 {
		t.Fatalf("Status = %+v", s)
	}
	if s := findSym(t, syms, "API_VERSION"); s.Kind != KindConst || s.Line != 15 {
		t.Fatalf("API_VERSION = %+v", s)
	}
	if s := findSym(t, syms, "fetchUser"); s.Kind != KindFunction || s.Line != 17 {
		t.Fatalf("fetchUser = %+v", s)
	}
	if s := findSym(t, syms, "renderPage"); s.Kind != KindFunction || s.Line != 21 {
		t.Fatalf("renderPage = %+v", s)
	}
	if s := findSym(t, syms, "UserService"); s.Kind != KindClass || s.Line != 25 {
		t.Fatalf("UserService = %+v", s)
	}
	if s := findSym(t, syms, "load"); s.Kind != KindMethod || s.Line != 26 || s.Receiver != "UserService" {
		t.Fatalf("load = %+v", s)
	}
}

func TestExtractPythonSymbols(t *testing.T) {
	src := []byte(`"""
def fake_in_docstring():
    pass
"""

MAX_RETRIES = 3

# def commented(): pass
async def fetch_all(url: str):
    return []

class Client:
    def __init__(self, base: str):
        self.base = base

    async def get(self, path: str):
        return path
`)
	syms := ExtractSymbols("/acme/client.py", src)

	for _, s := range syms {
		if s.Name == "fake_in_docstring" || s.Name == "commented" {
			t.Fatalf("unexpected python symbol: %+v", s)
		}
	}
	if s := findSym(t, syms, "MAX_RETRIES"); s.Kind != KindConst || s.Line != 6 {
		t.Fatalf("MAX_RETRIES = %+v", s)
	}
	if s := findSym(t, syms, "fetch_all"); s.Kind != KindFunction || s.Line != 9 {
		t.Fatalf("fetch_all = %+v", s)
	}
	if s := findSym(t, syms, "Client"); s.Kind != KindClass || s.Line != 12 {
		t.Fatalf("Client = %+v", s)
	}
	if s := findSym(t, syms, "get"); s.Kind != KindMethod || s.Line != 16 || s.Receiver != "Client" {
		t.Fatalf("get = %+v", s)
	}
}

func TestExtractRustSymbols(t *testing.T) {
	src := []byte(`pub const MAX_SIZE: usize = 1024;

pub struct Cache<T> {
    items: Vec<T>,
}

pub trait Store {
    fn get(&self, key: &str) -> Option<String>;
}

pub enum Mode {
    Fast,
}

pub type Key = String;

impl<T> Cache<T> {
    pub fn len(&self) -> usize {
        self.items.len()
    }
}

pub async fn run_server() {}
`)
	syms := ExtractSymbols("/acme/src/lib.rs", src)

	if s := findSym(t, syms, "MAX_SIZE"); s.Kind != KindConst {
		t.Fatalf("MAX_SIZE = %+v", s)
	}
	if s := findSym(t, syms, "Cache"); s.Kind != KindStruct {
		t.Fatalf("Cache = %+v", s)
	}
	if s := findSym(t, syms, "Store"); s.Kind != KindInterface {
		t.Fatalf("Store = %+v", s)
	}
	if s := findSym(t, syms, "get"); s.Kind != KindMethod || s.Receiver != "Store" {
		t.Fatalf("get = %+v", s)
	}
	if s := findSym(t, syms, "Mode"); s.Kind != KindType {
		t.Fatalf("Mode = %+v", s)
	}
	if s := findSym(t, syms, "Key"); s.Kind != KindType {
		t.Fatalf("Key = %+v", s)
	}
	if s := findSym(t, syms, "len"); s.Kind != KindMethod || s.Receiver != "Cache" {
		t.Fatalf("len = %+v", s)
	}
	if s := findSym(t, syms, "run_server"); s.Kind != KindFunction {
		t.Fatalf("run_server = %+v", s)
	}
}

func TestExtractJavaCSharpCCppProtoSymbols(t *testing.T) {
	javaSrc := []byte(`public interface Greeter {
    String greet(String name);
}
public class DefaultGreeter implements Greeter {
    public static final int TIMEOUT = 30;
    public String greet(String name) {
        return "hi " + name;
    }
}
`)
	javaSyms := ExtractSymbols("/acme/Greeter.java", javaSrc)
	if s := findSym(t, javaSyms, "Greeter"); s.Kind != KindInterface {
		t.Fatalf("Greeter = %+v", s)
	}
	if s := findSym(t, javaSyms, "DefaultGreeter"); s.Kind != KindClass {
		t.Fatalf("DefaultGreeter = %+v", s)
	}
	if s := findSym(t, javaSyms, "TIMEOUT"); s.Kind != KindConst {
		t.Fatalf("TIMEOUT = %+v", s)
	}
	if s := findSym(t, javaSyms, "greet"); s.Kind != KindMethod {
		t.Fatalf("greet = %+v", s)
	}

	cppSrc := []byte(`#define MAX_NODES 128
struct Node {
    int id;
};
class Engine {
    void start() {}
};
int Engine::stop() { return 0; }
int compute_sum(int a, int b) { return a + b; }
`)
	cppSyms := ExtractSymbols("/acme/engine.cpp", cppSrc)
	if s := findSym(t, cppSyms, "MAX_NODES"); s.Kind != KindConst {
		t.Fatalf("MAX_NODES = %+v", s)
	}
	if s := findSym(t, cppSyms, "Node"); s.Kind != KindStruct {
		t.Fatalf("Node = %+v", s)
	}
	if s := findSym(t, cppSyms, "Engine"); s.Kind != KindClass {
		t.Fatalf("Engine = %+v", s)
	}
	if s := findSym(t, cppSyms, "start"); s.Kind != KindMethod || s.Receiver != "Engine" {
		t.Fatalf("start = %+v", s)
	}
	if s := findSym(t, cppSyms, "stop"); s.Kind != KindMethod || s.Receiver != "Engine" {
		t.Fatalf("stop = %+v", s)
	}
	if s := findSym(t, cppSyms, "compute_sum"); s.Kind != KindFunction {
		t.Fatalf("compute_sum = %+v", s)
	}

	protoSrc := []byte(`syntax = "proto3";
service RepositoryService {
  rpc ReadTrees(ReadTreesRequest) returns (ReadTreesResponse);
}
message ReadTreesRequest {
  string path = 1;
}
enum EntryKind {
  ENTRY_KIND_UNSPECIFIED = 0;
}
`)
	protoSyms := ExtractSymbols("/acme/repo.proto", protoSrc)
	if s := findSym(t, protoSyms, "RepositoryService"); s.Kind != KindInterface {
		t.Fatalf("RepositoryService = %+v", s)
	}
	if s := findSym(t, protoSyms, "ReadTrees"); s.Kind != KindMethod || s.Receiver != "RepositoryService" {
		t.Fatalf("ReadTrees = %+v", s)
	}
	if s := findSym(t, protoSyms, "ReadTreesRequest"); s.Kind != KindStruct {
		t.Fatalf("ReadTreesRequest = %+v", s)
	}
	if s := findSym(t, protoSyms, "EntryKind"); s.Kind != KindType {
		t.Fatalf("EntryKind = %+v", s)
	}
}

func TestNormalizeKind(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "", true},
		{"function", KindFunction, true},
		{"FUNC", KindFunction, true},
		{"method", KindMethod, true},
		{"struct", KindStruct, true},
		{"interface", KindInterface, true},
		{"class", KindClass, true},
		{"type", KindType, true},
		{"const", KindConst, true},
		{"bogus", "", false},
	} {
		got, ok := NormalizeKind(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeKind(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
