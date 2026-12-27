package storage

import "context"

type primaryReadContextKey struct{}

// WithPrimaryRead marks ctx so lag-sensitive read queries (such as
// SliceStore.CoveringIDsByPath during slice-bound automation dispatch) bypass
// any read replica and read directly from the primary database.
func WithPrimaryRead(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, primaryReadContextKey{}, true)
}

// UsePrimaryRead reports whether ctx requests a consistent primary-database read.
func UsePrimaryRead(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(primaryReadContextKey{}).(bool)
	return v
}
