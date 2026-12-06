package service_test

import (
	"fmt"

	"gitslice.io/gitslice/server/service"
)

func ExampleNew() {
	var stores service.Stores
	var objectStore service.ObjectStore

	// Pass storage backends, an object store, and an optional analytics client
	// to construct all Gitslice RPC service handlers.
	handlers := service.New(stores, objectStore, nil)
	fmt.Println(handlers.Slice != nil && handlers.Repository != nil)
	// Output:
	// true
}
