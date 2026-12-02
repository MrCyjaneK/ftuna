package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/mrcyjanek/ftuna/internal/store/s3store"
)

func TestDisableKeepsTheFirstDate(t *testing.T) {
	store := &memStore{objs: map[string][]byte{}}
	now := time.Date(2026, 12, 2, 17, 45, 0, 0, time.UTC)
	when, already, err := Disable(context.Background(), store, "5.3.0.10", now)
	if err != nil {
		t.Fatal(err)
	}
	if already {
		t.Fatal("first disable reported an existing schedule")
	}
	want := now.Add(disableAfter)
	if !when.Equal(want) {
		t.Fatalf("delete_at %s, want %s", when, want)
	}
	if string(store.objs[DisabledKey("5.3.0.10")]) != `{"version":1,"delete_at":"2027-03-02T17:45:00Z"}`+"\n" {
		t.Fatalf("marker %s", store.objs[DisabledKey("5.3.0.10")])
	}
	later, already, err := Disable(context.Background(), store, "5.3.0.10", now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !already || !later.Equal(want) {
		t.Fatalf("second disable %s already=%v, want %s", later, already, want)
	}
	if store.puts != 1 {
		t.Fatalf("puts %d, want 1", store.puts)
	}
}

func TestCancelAndRequireEnabled(t *testing.T) {
	store := &memStore{objs: map[string][]byte{}}
	ctx := context.Background()
	if err := RequireEnabled(ctx, store, "5.3.0.10"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Disable(ctx, store, "5.3.0.10", time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	err := RequireEnabled(ctx, store, "5.3.0.10")
	if err == nil || err.Error() != "5.3.0.10 is scheduled for deletion on 2027-03-02; ftuna repo cancel 5.3.0.10" {
		t.Fatalf("require: %v", err)
	}
	if err := CancelDisable(ctx, store, "5.3.0.10"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.objs[DisabledKey("5.3.0.10")]; ok {
		t.Fatal("marker still stored")
	}
	if err := CancelDisable(ctx, store, "5.3.0.10"); err == nil {
		t.Fatal("cancel of a live version succeeded")
	}
	if err := RequireEnabled(ctx, store, "5.3.0.10"); err != nil {
		t.Fatal(err)
	}
}

type memStore struct {
	objs map[string][]byte
	puts int
}

func (m *memStore) GetIfExists(_ context.Context, key string) ([]byte, bool, error) {
	body, ok := m.objs[key]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), body...), true, nil
}

func (m *memStore) PutBytes(_ context.Context, key, _ string, body []byte, _ map[string]string) (s3store.PutResult, error) {
	m.puts++
	m.objs[key] = append([]byte(nil), body...)
	return s3store.PutResult{}, nil
}

func (m *memStore) Delete(_ context.Context, key string) error {
	delete(m.objs, key)
	return nil
}
