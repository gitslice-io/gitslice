// Package all bundles all 11 first-party language plugins into a ready-to-use
// lang.Registry without global init() side effects.
package all

import (
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/blood"
	"gitslice.io/gitslice/build/lang/cc"
	"gitslice.io/gitslice/build/lang/csharp"
	"gitslice.io/gitslice/build/lang/golang"
	"gitslice.io/gitslice/build/lang/jvm"
	"gitslice.io/gitslice/build/lang/proto"
	"gitslice.io/gitslice/build/lang/python"
	"gitslice.io/gitslice/build/lang/rust"
	"gitslice.io/gitslice/build/lang/swift"
	"gitslice.io/gitslice/build/lang/typescript"
	"gitslice.io/gitslice/build/lang/zig"
)

// DefaultRegistry returns a new lang.Registry populated with all 11 supported
// language ecosystem plugins.
func DefaultRegistry() *lang.Registry {
	return lang.NewRegistry(
		golang.New(),
		rust.New(),
		typescript.New(),
		python.New(),
		jvm.New(),
		cc.New(),
		csharp.New(),
		swift.New(),
		blood.New(),
		zig.New(),
		proto.New(),
	)
}
