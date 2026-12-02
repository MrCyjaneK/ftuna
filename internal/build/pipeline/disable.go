package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mrcyjanek/ftuna/internal/store/s3store"
)

const disableAfter = 90 * 24 * time.Hour

// markerStore is the slice of S3 used to schedule a version for deletion.
type markerStore interface {
	GetIfExists(ctx context.Context, key string) ([]byte, bool, error)
	PutBytes(ctx context.Context, key, contentType string, body []byte, meta map[string]string) (s3store.PutResult, error)
	Delete(ctx context.Context, key string) error
}

type disabledDoc struct {
	Version  int    `json:"version"`
	DeleteAt string `json:"delete_at"`
}

func DisabledKey(version string) string {
	return PublicRoot + version + "/disabled.json"
}

// ReadDisabled reports the scheduled deletion time. ok is false when the
// version has no marker.
func ReadDisabled(ctx context.Context, store markerStore, version string) (time.Time, bool, error) {
	body, ok, err := store.GetIfExists(ctx, DisabledKey(version))
	if err != nil || !ok {
		return time.Time{}, false, err
	}
	when, err := parseDisabled(body)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("%s: %w", DisabledKey(version), err)
	}
	return when, true, nil
}

// Disable schedules version for deletion 90 days after now. A marker that is
// already there is left alone, and already is true.
func Disable(ctx context.Context, store markerStore, version string, now time.Time) (when time.Time, already bool, err error) {
	if when, already, err = ReadDisabled(ctx, store, version); err != nil || already {
		return when, already, err
	}
	when = now.UTC().Add(disableAfter)
	doc := disabledDoc{Version: 1, DeleteAt: when.Format(time.RFC3339)}
	raw, err := json.Marshal(doc)
	if err != nil {
		return time.Time{}, false, err
	}
	raw = append(raw, '\n')
	if _, err := store.PutBytes(ctx, DisabledKey(version), "application/json", raw, nil); err != nil {
		return time.Time{}, false, err
	}
	return when, false, nil
}

// CancelDisable removes a scheduled deletion. It fails when there is no marker.
func CancelDisable(ctx context.Context, store markerStore, version string) error {
	_, ok, err := ReadDisabled(ctx, store, version)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s is not scheduled for deletion", version)
	}
	return store.Delete(ctx, DisabledKey(version))
}

// RequireEnabled rejects a version whose deletion is scheduled.
func RequireEnabled(ctx context.Context, store markerStore, version string) error {
	when, ok, err := ReadDisabled(ctx, store, version)
	if err != nil || !ok {
		return err
	}
	return fmt.Errorf("%s is scheduled for deletion on %s; ftuna repo cancel %s", version, when.UTC().Format("2006-01-02"), version)
}

func parseDisabled(body []byte) (time.Time, error) {
	var doc disabledDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return time.Time{}, fmt.Errorf("disabled.json: %w", err)
	}
	if doc.Version != 1 {
		return time.Time{}, fmt.Errorf("disabled.json: version %d", doc.Version)
	}
	when, err := time.Parse(time.RFC3339, doc.DeleteAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("disabled.json: %w", err)
	}
	return when, nil
}
