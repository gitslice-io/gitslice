package memory

import (
	"context"
	"errors"
	"reflect"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestChangesetStoreDoesNotResolveDeprecatedHandle(t *testing.T) {
	ctx := context.Background()
	stores := New()
	ref := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	if _, err := stores.Slices.Create(ctx, "user_acme", ref, []string{"/acme/payment"}, "private", 0); err != nil {
		t.Fatal(err)
	}
	cs, err := stores.Changesets.Create(ctx, "user_acme", &corev1.CreateChangesetRequest{AuthoringSlice: ref})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := stores.Changesets.Get(ctx, "acme:payment@1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Get(deprecated handle) error = %v, want ErrNotFound", err)
	}
	if _, err := stores.Changesets.Get(ctx, cs.Id); err != nil {
		t.Fatalf("Get(full id) error = %v", err)
	}
}

func TestSliceSecretsCRUDAndNameValidation(t *testing.T) {
	ctx := context.Background()
	stores := New()
	slice, err := stores.Slices.Create(ctx, "user_acme", &corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private", 0)
	if err != nil {
		t.Fatal(err)
	}

	invalidNames := []string{"", "token", "1TOKEN", "TOKEN-NAME", "TOKEN NAME", "TOKEN.name", "TOKEN/value"}
	for _, name := range invalidNames {
		if err := stores.Slices.SetSliceSecret(ctx, slice.Id, name, "value", "user_acme"); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("SetSliceSecret(%q) error = %v, want ErrInvalid", name, err)
		}
		if err := stores.Slices.DeleteSliceSecret(ctx, slice.Id, name, "user_acme"); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("DeleteSliceSecret(%q) error = %v, want ErrInvalid", name, err)
		}
	}

	if err := stores.Slices.SetSliceSecret(ctx, slice.Id, "CI_TOKEN", "v1", "user_acme"); err != nil {
		t.Fatalf("SetSliceSecret CI_TOKEN: %v", err)
	}
	if err := stores.Slices.SetSliceSecret(ctx, slice.Id, "_LEADING_UNDERSCORE", "underscore", "user_acme"); err != nil {
		t.Fatalf("SetSliceSecret _LEADING_UNDERSCORE: %v", err)
	}
	if err := stores.Slices.SetSliceSecret(ctx, slice.Id, "CI_TOKEN", "v2", "user_acme"); err != nil {
		t.Fatalf("SetSliceSecret CI_TOKEN upsert: %v", err)
	}

	names := sliceSecretNames(t, stores, slice.Id)
	if want := []string{"CI_TOKEN", "_LEADING_UNDERSCORE"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("slice secret names = %#v, want %#v", names, want)
	}

	secrets, err := stores.Slices.SecretValuesAt(ctx, "/acme/payment")
	if err != nil {
		t.Fatalf("SecretValuesAt: %v", err)
	}
	if got := secrets["CI_TOKEN"]; got != "v2" {
		t.Fatalf("CI_TOKEN = %q, want v2", got)
	}
	secrets["CI_TOKEN"] = "mutated"
	secrets, err = stores.Slices.SecretValuesAt(ctx, "/acme/payment")
	if err != nil {
		t.Fatalf("SecretValuesAt after mutation: %v", err)
	}
	if got := secrets["CI_TOKEN"]; got != "v2" {
		t.Fatalf("CI_TOKEN after returned map mutation = %q, want v2", got)
	}

	if err := stores.Slices.DeleteSliceSecret(ctx, slice.Id, "CI_TOKEN", "user_acme"); err != nil {
		t.Fatalf("DeleteSliceSecret CI_TOKEN: %v", err)
	}
	names = sliceSecretNames(t, stores, slice.Id)
	if want := []string{"_LEADING_UNDERSCORE"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("slice secret names after delete = %#v, want %#v", names, want)
	}
}

func sliceSecretNames(t *testing.T, stores *Stores, sliceID string) []string {
	t.Helper()
	secrets, err := stores.Slices.ListSliceSecrets(context.Background(), sliceID)
	if err != nil {
		t.Fatalf("ListSliceSecrets: %v", err)
	}
	var names []string
	for _, secret := range secrets {
		names = append(names, secret.Name)
	}
	return names
}
