package reqid_test

import (
	"context"
	"testing"

	"github.com/jveko/trellis/internal/reqid"
)

func TestNewReturnsUniqueLowercaseHexIDs(t *testing.T) {
	t.Parallel()
	const calls = 1000
	seen := make(map[string]struct{}, calls)
	for i := range calls {
		id := reqid.New()
		if len(id) != 32 {
			t.Fatalf("New() = %q (len %d), want 32-char hex ID", id, len(id))
		}
		for j := range len(id) {
			c := id[j]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				t.Fatalf("New() = %q contains non-lowercase-hex char %q at %d", id, c, j)
			}
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("New() returned duplicate id %q on call %d", id, i)
		}
		seen[id] = struct{}{}
	}
}

func TestWithFromContextRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := reqid.With(context.Background(), "req-123")
	if got := reqid.FromContext(ctx); got != "req-123" {
		t.Fatalf("FromContext() = %q, want %q", got, "req-123")
	}
	overridden := reqid.With(ctx, "req-456")
	if got := reqid.FromContext(overridden); got != "req-456" {
		t.Fatalf("FromContext(overridden) = %q, want %q", got, "req-456")
	}
	if got := reqid.FromContext(reqid.With(context.Background(), "")); got != "" {
		t.Fatalf("FromContext(With empty id) = %q, want empty", got)
	}
}

func TestFromContextAbsentOrZeroValue(t *testing.T) {
	t.Parallel()
	if got := reqid.FromContext(context.Background()); got != "" {
		t.Fatalf("FromContext(background) = %q, want empty", got)
	}
	if got := reqid.FromContext(context.TODO()); got != "" {
		t.Fatalf("FromContext(TODO) = %q, want empty", got)
	}
	type otherKey struct{}
	other := context.WithValue(context.Background(), otherKey{}, "other-value")
	if got := reqid.FromContext(other); got != "" {
		t.Fatalf("FromContext(unrelated value) = %q, want empty", got)
	}
	var zero context.Context
	if got := reqid.FromContext(zero); got != "" {
		t.Fatalf("FromContext(zero) = %q, want empty", got)
	}
}

func TestWithDoesNotMutateParentContext(t *testing.T) {
	t.Parallel()
	parent := context.Background()
	child := reqid.With(parent, "child-id")
	if got := reqid.FromContext(parent); got != "" {
		t.Fatalf("FromContext(parent) after With = %q, want empty", got)
	}
	if got := reqid.FromContext(child); got != "child-id" {
		t.Fatalf("FromContext(child) = %q, want child-id", got)
	}
	grandchild := reqid.With(child, "grandchild-id")
	if got := reqid.FromContext(child); got != "child-id" {
		t.Fatalf("FromContext(child) after grandchild With = %q, want child-id", got)
	}
	if got := reqid.FromContext(grandchild); got != "grandchild-id" {
		t.Fatalf("FromContext(grandchild) = %q, want grandchild-id", got)
	}
}
